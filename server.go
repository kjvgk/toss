package main

import (
	"archive/zip"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"rsc.io/qr"
)

//go:embed web
var webFS embed.FS

const (
	cookieName = "toss"
	maxText    = 500_000
	maxChunk   = 64 << 20
	maxFiles   = 2000
)

// Only these are ever shown inside the page. Everything else is download-only,
// so a received HTML or SVG file can never run as part of Toss.
var inlineTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
	".webp": "image/webp", ".heic": "image/heic", ".heif": "image/heif", ".avif": "image/avif",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
}

type Server struct {
	*Store
	port int
	quit func()
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	static := http.FileServerFS(sub)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' "+s.stableURL()+"; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		static.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /api/hello", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "toss") })
	mux.HandleFunc("POST /api/pair", s.pair)
	mux.HandleFunc("GET /api/events", s.authed(s.events))
	mux.HandleFunc("GET /api/state", s.authed(func(w http.ResponseWriter, r *http.Request, me string) {
		s.mu.Lock()
		v := s.view(me)
		s.mu.Unlock()
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/handoff", s.authed(s.makeHandoff))
	mux.HandleFunc("POST /api/transfers", s.authed(s.create))
	mux.HandleFunc("DELETE /api/transfers/{id}", s.authed(s.remove))
	mux.HandleFunc("POST /api/transfers/{id}/seen", s.authed(s.seen))
	mux.HandleFunc("PUT /api/files/{id}", s.authed(s.upload))
	mux.HandleFunc("PATCH /api/devices/{id}", s.authed(s.rename))
	mux.HandleFunc("DELETE /api/devices/{id}", s.authed(s.unpair))
	mux.HandleFunc("POST /api/pc/{action}", s.authed(s.pcAction))
	mux.HandleFunc("GET /f/{id}", s.authed(s.download))
	mux.HandleFunc("GET /z/{id}", s.authed(s.downloadZip))
	return s.guard(mux)
}

// guard keeps out other networks and other websites.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !localAddr(remoteIP(r)) {
			fail(w, 403, "Toss only works on your own network.")
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if r.URL.Path == "/dot.gif" {
			h.Set("Cross-Origin-Resource-Policy", "cross-origin") // probed from the IP address page
		}
		// A custom header cannot be sent cross-site without a CORS approval we never give.
		if r.Method != "GET" && r.Method != "HEAD" && r.Header.Get("X-Toss") == "" {
			fail(w, 403, "Request refused.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func remoteIP(r *http.Request) net.IP {
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	return net.ParseIP(h)
}

var cgnat = net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)} // Tailscale and similar

func localAddr(ip net.IP) bool {
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip))
}

// whoami identifies the caller: the PC's own browser is trusted by address (the
// Host check stops DNS rebinding), everyone else by the cookie from pairing.
func (s *Server) whoami(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if remoteIP(r).IsLoopback() && (host == "127.0.0.1" || host == "localhost") {
		return pcID
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.Devices {
		if d.ID != pcID && subtle.ConstantTimeCompare([]byte(d.Token), []byte(c.Value)) == 1 {
			return d.ID
		}
	}
	return ""
}

func (s *Server) authed(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		me := s.whoami(r)
		if me == "" {
			fail(w, 401, "This device isn't paired yet.")
			return
		}
		h(w, r, me)
	}
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) { reply(w, code, map[string]any{"error": msg}) }

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(v); err != nil {
		fail(w, 400, "That request couldn't be read.")
		return false
	}
	return true
}

// ---- pairing ----

func (s *Server) pair(w http.ResponseWriter, r *http.Request) {
	var in struct{ Key, Code, Handoff, Name, Kind string }
	if !readJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Handoff != "" {
		h, ok := s.handoffs[in.Handoff]
		delete(s.handoffs, in.Handoff)
		d := s.device(h.device)
		if !ok || d == nil || time.Now().After(h.expires) {
			fail(w, 403, "That link has expired. Scan the code on your PC again.")
			return
		}
		setCookie(w, d.Token)
		reply(w, 200, map[string]any{"ok": true})
		return
	}
	if in.Key != "" {
		if subtle.ConstantTimeCompare([]byte(in.Key), []byte(s.pairKey)) != 1 {
			fail(w, 403, "That code was already used. Scan the one on your PC now.")
			return
		}
	} else {
		if time.Now().Before(s.lockedUntil) {
			fail(w, 429, "Too many tries. Wait a minute, then use the new code on your PC.")
			return
		}
		if subtle.ConstantTimeCompare([]byte(in.Code), []byte(s.pairCode)) != 1 {
			if s.badCodes++; s.badCodes >= 6 {
				s.rotatePairing()
				s.lockedUntil = time.Now().Add(time.Minute)
				s.notify()
			}
			fail(w, 403, "That code doesn't match the one on your PC.")
			return
		}
	}
	kind := in.Kind
	if kind != "iphone" && kind != "ipad" && kind != "phone" {
		kind = "computer"
	}
	name := cleanLabel(in.Name, 40)
	if name == "" {
		name = "New device"
	}
	d := &Device{ID: newID(8), Name: s.uniqueName(name), Kind: kind, Token: newID(32), LastSeen: time.Now()}
	s.Devices = append(s.Devices, d)
	s.rotatePairing()
	s.changed()
	setCookie(w, d.Token)
	reply(w, 200, map[string]any{"ok": true})
}

func (s *Server) uniqueName(name string) string {
	try := name
	for i := 2; ; i++ {
		taken := false
		for _, d := range s.Devices {
			taken = taken || strings.EqualFold(d.Name, try)
		}
		if !taken {
			return try
		}
		try = fmt.Sprintf("%s %d", name, i)
	}
}

func setCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 400 * 24 * 3600})
}

// makeHandoff lets a paired device carry its pairing from the PC's IP address
// to its .local name, which keeps working when the router changes the address.
func (s *Server) makeHandoff(w http.ResponseWriter, r *http.Request, me string) {
	code := newID(16)
	s.mu.Lock()
	for k, h := range s.handoffs {
		if time.Now().After(h.expires) {
			delete(s.handoffs, k)
		}
	}
	s.handoffs[code] = handoff{me, time.Now().Add(time.Minute)}
	s.mu.Unlock()
	reply(w, 200, map[string]any{"code": code})
}

var plainHost = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func (s *Server) stableURL() string {
	h, _ := os.Hostname()
	h = strings.TrimSuffix(h, ".local")
	if !plainHost.MatchString(h) {
		return ""
	}
	return fmt.Sprintf("http://%s.local:%d", strings.ToLower(h), s.port)
}

// addresses lists this PC's local addresses, the one used for internet traffic first.
func addresses() []string {
	var best string
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil { // sends nothing, only picks a route
		best = c.LocalAddr().(*net.UDPAddr).IP.String()
		c.Close()
	}
	out := []string{}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || n.IP.IsLinkLocalUnicast() || !localAddr(n.IP) {
				continue
			}
			if ip := n.IP.String(); ip == best {
				out = append([]string{ip}, out...)
			} else {
				out = append(out, ip)
			}
		}
	}
	return out
}

func qrPath(text string) (string, int) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", 0
	}
	var b strings.Builder
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if c.Black(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x, y)
			}
		}
	}
	return b.String(), c.Size
}

// ---- state pushed to pages ----

type fileView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Received int64  `json:"received"`
	Done     bool   `json:"done"`
	View     string `json:"view,omitempty"` // "image" or "video" when it can be shown
}

type transferView struct {
	ID        string     `json:"id"`
	Out       bool       `json:"out"`
	Peer      string     `json:"peer"`
	Text      string     `json:"text,omitempty"`
	Files     []fileView `json:"files"`
	Created   int64      `json:"created"`
	Complete  bool       `json:"complete"`
	Delivered bool       `json:"delivered"`
	Seen      bool       `json:"seen"`
}

// view builds what one device may see. Callers hold s.mu.
func (s *Server) view(me string) map[string]any {
	online := map[string]bool{pcID: true}
	for _, id := range s.subs {
		online[id] = true
	}
	devs := []map[string]any{}
	for _, d := range s.Devices {
		devs = append(devs, map[string]any{"id": d.ID, "name": d.Name, "kind": d.Kind, "online": online[d.ID]})
	}
	ts := []transferView{}
	for i := len(s.Transfers) - 1; i >= 0; i-- {
		t := s.Transfers[i]
		out := t.From == me
		if (!out && t.To != me) || (out && t.HideFrom) || (!out && t.HideTo) {
			continue
		}
		v := transferView{ID: t.ID, Out: out, Peer: t.From, Text: t.Text, Files: []fileView{}, Created: t.Created.UnixMilli(), Complete: t.complete(), Delivered: t.delivered(), Seen: t.Seen}
		if out {
			v.Peer = t.To
		}
		for _, f := range t.Files {
			kind, _, _ := strings.Cut(inlineTypes[strings.ToLower(filepath.Ext(f.Name))], "/")
			v.Files = append(v.Files, fileView{f.ID, f.Name, f.Size, f.Received, f.Done, kind})
		}
		ts = append(ts, v)
	}
	out := map[string]any{"me": me, "devices": devs, "transfers": ts}
	if me != pcID {
		out["stable"] = s.stableURL()
		return out
	}
	pairs := []map[string]any{}
	for _, ip := range addresses() {
		base := fmt.Sprintf("http://%s:%d", ip, s.port)
		p, n := qrPath(base + "/#p=" + s.pairKey)
		pairs = append(pairs, map[string]any{"address": strings.TrimPrefix(base, "http://"), "path": p, "size": n})
	}
	out["pair"] = map[string]any{"code": s.pairCode, "links": pairs}
	out["pc"] = map[string]any{"folder": s.downloads, "windows": isWindows, "autostart": autostartEnabled()}
	return out
}

func (s *Server) events(w http.ResponseWriter, r *http.Request, me string) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	c := make(chan struct{}, 1)
	c <- struct{}{}
	s.mu.Lock()
	s.subs[c] = me
	s.notify()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, c)
		if d := s.device(me); d != nil {
			d.LastSeen = time.Now()
		}
		s.notify()
		s.mu.Unlock()
	}()
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	for {
		msg := []byte(": ping\n\n")
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
		case <-c:
			s.mu.Lock()
			if s.device(me) == nil { // unpaired while connected
				s.mu.Unlock()
				return
			}
			b, _ := json.Marshal(s.view(me))
			s.mu.Unlock()
			msg = append(append([]byte("data: "), b...), "\n\n"...)
		}
		// A phone that locks vanishes without closing; the deadline notices.
		rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := w.Write(msg); err != nil || rc.Flush() != nil {
			return
		}
		select { // at most about eight updates a second
		case <-time.After(120 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
	}
}

// ---- sending ----

func (s *Server) create(w http.ResponseWriter, r *http.Request, me string) {
	var in struct {
		To, Text string
		Files    []struct {
			Name string
			Size int64
		}
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Text) > maxText || len(in.Files) > maxFiles {
		fail(w, 413, "That's too much for one go. Send it in smaller batches.")
		return
	}
	if in.Text == "" && len(in.Files) == 0 {
		fail(w, 400, "There's nothing to send.")
		return
	}
	now := time.Now()
	t := &Transfer{ID: newID(12), From: me, To: in.To, Text: in.Text, Created: now, Updated: now}
	ids := []string{}
	for _, f := range in.Files {
		if f.Size < 0 {
			fail(w, 400, "That file has no valid size.")
			return
		}
		x := &File{ID: newID(16), Name: safeName(f.Name), Size: f.Size}
		t.Files = append(t.Files, x)
		ids = append(ids, x.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.To == me || s.device(in.To) == nil {
		fail(w, 404, "That device is no longer paired.")
		return
	}
	s.Transfers = append(s.Transfers, t)
	s.changed()
	reply(w, 200, map[string]any{"id": t.ID, "files": ids})
}

// upload appends one chunk. If the connection drops, whatever arrived counts,
// and the 409 reply tells the sender where to continue.
func (s *Server) upload(w http.ResponseWriter, r *http.Request, me string) {
	s.mu.Lock()
	t, f := s.file(r.PathValue("id"))
	s.mu.Unlock()
	if f == nil || t.From != me {
		fail(w, 404, "This transfer was cancelled.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s.mu.Lock()
	got, done := f.Received, f.Done
	s.mu.Unlock()
	if done {
		reply(w, 200, map[string]any{"received": f.Size, "done": true})
		return
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset != got {
		reply(w, 409, map[string]any{"received": got})
		return
	}
	out, err := os.OpenFile(s.waitingPath(f), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fail(w, 507, "The PC couldn't save this file.")
		return
	}
	if _, err = out.Seek(got, io.SeekStart); err != nil {
		out.Close()
		fail(w, 507, "The PC couldn't save this file.")
		return
	}
	rc := http.NewResponseController(w)
	defer rc.SetReadDeadline(time.Time{})
	body := io.LimitReader(r.Body, min(maxChunk, f.Size-got))
	buf := make([]byte, 256<<10)
	var readErr, writeErr error
	for readErr == nil && writeErr == nil {
		rc.SetReadDeadline(time.Now().Add(20 * time.Second))
		var n int
		n, readErr = body.Read(buf)
		if n > 0 {
			if n, writeErr = out.Write(buf[:n]); n > 0 {
				got += int64(n)
				s.mu.Lock()
				gone := s.transfer(t.ID) == nil
				f.Received, t.Updated = got, time.Now()
				s.notify()
				s.mu.Unlock()
				if gone {
					out.Close()
					os.Remove(s.waitingPath(f))
					fail(w, 404, "This transfer was cancelled.")
					return
				}
			}
		}
	}
	writeErr = errors.Join(writeErr, out.Close())
	if writeErr != nil {
		fail(w, 507, "The PC couldn't save this file. Check that its drive has free space.")
		return
	}
	if readErr != io.EOF {
		return
	}
	if got == f.Size {
		if err := s.finish(t, f); err != nil {
			fail(w, 507, "The PC couldn't move this file into your Downloads folder.")
			return
		}
	} else {
		s.mu.Lock()
		s.save()
		s.mu.Unlock()
	}
	reply(w, 200, map[string]any{"received": got, "done": got == f.Size})
}

// remove clears an entry. Removing something you sent that hasn't been picked up
// cancels it; removing something you received deletes the waiting copy.
func (s *Server) remove(w http.ResponseWriter, r *http.Request, me string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer(r.PathValue("id"))
	if t == nil || (t.From != me && t.To != me) {
		reply(w, 200, map[string]any{"ok": true})
		return
	}
	switch {
	case !t.complete(), t.From == me && !t.delivered(), t.To == me && t.To != pcID:
		s.drop(t)
	case t.From == me:
		t.HideFrom = true
	default:
		t.HideTo = true
	}
	if t.HideFrom && t.HideTo {
		s.drop(t)
	}
	s.changed()
	reply(w, 200, map[string]any{"ok": true})
}

func (s *Server) seen(w http.ResponseWriter, r *http.Request, me string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.transfer(r.PathValue("id")); t != nil && t.To == me && !t.Seen {
		t.Seen = true
		s.changed()
	}
	reply(w, 200, map[string]any{"ok": true})
}

// ---- receiving ----

type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

func (s *Server) download(w http.ResponseWriter, r *http.Request, me string) {
	s.mu.Lock()
	t, f := s.file(r.PathValue("id"))
	ok := f != nil && f.Done && (t.To == me || t.From == me)
	var path string
	if ok {
		path = f.Path
	}
	s.mu.Unlock()
	if !ok {
		fail(w, 404, "This file is no longer available.")
		return
	}
	in, err := os.Open(path)
	if err != nil {
		fail(w, 404, "This file was moved or deleted on the PC.")
		return
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		fail(w, 404, "This file can't be read.")
		return
	}
	ctype, disposition := "application/octet-stream", "attachment"
	if m := inlineTypes[strings.ToLower(filepath.Ext(f.Name))]; m != "" {
		ctype = m
		if r.URL.Query().Has("view") {
			disposition = "inline"
		}
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": f.Name}))
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	cw := &countingWriter{ResponseWriter: w}
	http.ServeContent(cw, r, "", st.ModTime(), in)
	var start int64
	fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &start)
	if me == t.To && r.Method == "GET" && r.Context().Err() == nil && start+cw.n >= st.Size() {
		s.markFetched(f)
	}
}

func (s *Server) markFetched(files ...*File) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range files {
		f.Fetched = true
	}
	s.changed()
}

func (s *Server) downloadZip(w http.ResponseWriter, r *http.Request, me string) {
	s.mu.Lock()
	t := s.transfer(r.PathValue("id"))
	ok := t != nil && t.To == me && t.complete() && len(t.Files) > 0
	s.mu.Unlock()
	if !ok {
		fail(w, 404, "These files are no longer available.")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "Toss " + t.Created.Format("2006-01-02 15.04") + ".zip"}))
	z := zip.NewWriter(w)
	used := map[string]bool{}
	for _, f := range t.Files {
		name := f.Name
		for i := 2; used[strings.ToLower(name)]; i++ {
			ext := filepath.Ext(f.Name)
			name = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(f.Name, ext), i, ext)
		}
		used[strings.ToLower(name)] = true
		// Stored, not compressed: photos and videos don't shrink.
		if err := addToZip(z, name, f.Path); err != nil {
			panic(http.ErrAbortHandler) // a visibly failed download beats a silently short zip
		}
	}
	if z.Close() == nil && r.Context().Err() == nil {
		s.markFetched(t.Files...)
	}
}

func addToZip(z *zip.Writer, name, path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return err
}

// ---- devices and PC controls ----

func (s *Server) rename(w http.ResponseWriter, r *http.Request, me string) {
	id := r.PathValue("id")
	var in struct{ Name string }
	if !readJSON(w, r, &in) {
		return
	}
	name := cleanLabel(in.Name, 40)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.device(id)
	if d == nil || (me != pcID && me != id) || name == "" {
		fail(w, 400, "That name can't be used.")
		return
	}
	d.Name = name
	s.changed()
	reply(w, 200, map[string]any{"ok": true})
}

func (s *Server) unpair(w http.ResponseWriter, r *http.Request, me string) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == pcID || (me != pcID && me != id) {
		fail(w, 403, "Only your PC can remove other devices.")
		return
	}
	for i, d := range s.Devices {
		if d.ID == id {
			s.Devices = append(s.Devices[:i:i], s.Devices[i+1:]...)
			break
		}
	}
	for _, t := range append([]*Transfer(nil), s.Transfers...) {
		if t.From == id || t.To == id {
			s.drop(t)
		}
	}
	s.changed()
	reply(w, 200, map[string]any{"ok": true})
}

func (s *Server) pcAction(w http.ResponseWriter, r *http.Request, me string) {
	if me != pcID {
		fail(w, 403, "Only your PC can do that.")
		return
	}
	var err error
	switch r.PathValue("action") {
	case "folder":
		if err = os.MkdirAll(s.downloads, 0o755); err == nil {
			err = openPath(s.downloads)
		}
	case "autostart-on":
		err = setAutostart(true)
	case "autostart-off":
		err = setAutostart(false)
	case "firewall":
		err = requestFirewallRule()
	case "quit":
		reply(w, 200, map[string]any{"ok": true})
		go func() { time.Sleep(300 * time.Millisecond); s.quit() }()
		return
	default:
		fail(w, 404, "Unknown action.")
		return
	}
	if err != nil {
		fail(w, 500, "Windows didn't allow that: "+err.Error())
		return
	}
	s.mu.Lock()
	s.notify()
	s.mu.Unlock()
	reply(w, 200, map[string]any{"ok": true})
}
