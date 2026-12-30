package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type client struct {
	t      *testing.T
	s      *Server
	remote string
	host   string
	cookie *http.Cookie
}

func setup(t *testing.T) (*Server, *client) {
	st, err := openStore(t.TempDir(), filepath.Join(t.TempDir(), "Toss"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: st, port: 4747, quit: func() {}}
	return s, &client{t: t, s: s, remote: "127.0.0.1:5", host: "127.0.0.1:4747"}
}

func (c *client) do(method, url, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.RemoteAddr, r.Host = c.remote, c.host
	r.Header.Set("X-Toss", "1")
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	c.s.handler().ServeHTTP(w, r)
	return w
}

func (c *client) want(code int, method, url, body string) map[string]any {
	c.t.Helper()
	w := c.do(method, url, body)
	if w.Code != code {
		c.t.Fatalf("%s %s = %d %s, want %d", method, url, w.Code, w.Body, code)
	}
	var m map[string]any
	json.Unmarshal(w.Body.Bytes(), &m)
	return m
}

func phone(t *testing.T, s *Server, name string) (*client, string) {
	t.Helper()
	c := &client{t: t, s: s, remote: "192.168.1.9:5", host: "192.168.1.2:4747"}
	w := c.do("POST", "/api/pair", fmt.Sprintf(`{"key":%q,"name":%q,"kind":"iphone"}`, s.pairKey, name))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	c.cookie = w.Result().Cookies()[0]
	return c, c.want(200, "GET", "/api/state", "")["me"].(string)
}

func (c *client) send(to, name, data string) (transfer, file string) {
	c.t.Helper()
	m := c.want(200, "POST", "/api/transfers", fmt.Sprintf(`{"to":%q,"files":[{"name":%q,"size":%d}]}`, to, name, len(data)))
	file = m["files"].([]any)[0].(string)
	c.want(200, "PUT", "/api/files/"+file+"?offset=0", data)
	return m["id"].(string), file
}

func TestAccess(t *testing.T) {
	s, pc := setup(t)
	pc.want(200, "GET", "/api/state", "")
	stranger := &client{t: t, s: s, remote: "192.168.1.50:5", host: "192.168.1.2:4747"}
	stranger.want(401, "GET", "/api/state", "")
	stranger.host = "127.0.0.1:4747" // forged Host
	stranger.want(401, "GET", "/api/state", "")
	(&client{t: t, s: s, remote: "8.8.8.8:5", host: "x"}).want(403, "GET", "/", "")
	(&client{t: t, s: s, remote: "127.0.0.1:5", host: "evil.example:4747"}).want(401, "GET", "/api/state", "") // DNS rebinding
	if w := pc.do("POST", "/api/pc/quit", "", "X-Toss", ""); w.Code != 403 {
		t.Fatal("cross-site request accepted")
	}
	a, _ := phone(t, s, "iPhone")
	b, _ := phone(t, s, "iPad")
	a.want(403, "POST", "/api/pc/quit", "")
	st := a.want(200, "GET", "/api/state", "")
	if st["pair"] != nil {
		t.Fatal("pairing code leaked to a phone")
	}
	_, f := a.send("pc", "secret.txt", "hi")
	b.want(404, "GET", "/f/"+f, "")
	b.want(404, "PUT", "/api/files/"+f+"?offset=0", "x")
}

func TestPairing(t *testing.T) {
	s, _ := setup(t)
	c := &client{t: t, s: s, remote: "192.168.1.9:5", host: "h"}
	used := s.pairKey
	phone(t, s, "iPhone")
	c.want(403, "POST", "/api/pair", fmt.Sprintf(`{"key":%q}`, used))
	old := s.pairCode
	for i := 0; i < 6; i++ {
		c.want(403, "POST", "/api/pair", `{"code":"nope"}`)
	}
	if s.pairCode == old {
		t.Fatal("code not replaced after wrong guesses")
	}
	c.want(429, "POST", "/api/pair", fmt.Sprintf(`{"code":%q}`, s.pairCode))
	p, id := phone(t, s, "iPhone")
	h := p.want(200, "POST", "/api/handoff", "")["code"].(string)
	w := c.do("POST", "/api/pair", fmt.Sprintf(`{"handoff":%q}`, h))
	c.cookie = w.Result().Cookies()[0]
	if got := c.want(200, "GET", "/api/state", "")["me"]; got != id {
		t.Fatal("handoff changed identity", got)
	}
	c.want(403, "POST", "/api/pair", fmt.Sprintf(`{"handoff":%q}`, h))
	p.want(200, "DELETE", "/api/devices/"+id, "")
	p.want(401, "GET", "/api/state", "")
}

func TestToPCNeverOverwrites(t *testing.T) {
	s, _ := setup(t)
	a, _ := phone(t, s, "iPhone")
	a.send("pc", `..\..\evil.txt`, "zero")
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); a.send("pc", "a.txt", "one") }()
	}
	wg.Wait()
	a.send("pc", "empty", "")
	es, _ := os.ReadDir(s.downloads)
	if len(es) != 7 {
		t.Fatal(es)
	}
	id, _ := a.send("pc", "keep.txt", "x")
	a.want(200, "DELETE", "/api/transfers/"+id, "")
	if _, err := os.Stat(filepath.Join(s.downloads, "keep.txt")); err != nil {
		t.Fatal("clearing history deleted a saved file")
	}
}

type dropping struct{ io.Reader }

func (d dropping) Read(b []byte) (int, error) {
	n, err := d.Reader.Read(b)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func TestResume(t *testing.T) {
	s, pc := setup(t)
	a, id := phone(t, s, "iPhone")
	m := pc.want(200, "POST", "/api/transfers", fmt.Sprintf(`{"to":%q,"files":[{"name":"b.bin","size":10}]}`, id))
	f := m["files"].([]any)[0].(string)
	r := httptest.NewRequest("PUT", "/api/files/"+f+"?offset=0", dropping{strings.NewReader("0123")})
	r.RemoteAddr, r.Host = pc.remote, pc.host
	r.Header.Set("X-Toss", "1")
	s.handler().ServeHTTP(httptest.NewRecorder(), r)
	a.want(404, "GET", "/f/"+f, "") // not until complete
	if got := pc.want(409, "PUT", "/api/files/"+f+"?offset=0", "0123456789")["received"]; got != 4.0 {
		t.Fatal(got)
	}
	pc.want(200, "PUT", "/api/files/"+f+"?offset=4", "456789EXTRA")
	if w := a.do("GET", "/f/"+f, ""); w.Body.String() != "0123456789" {
		t.Fatal(w.Body)
	}
	// Survives a restart.
	again, err := openStore(s.dir, s.downloads)
	if err != nil || len(again.Transfers) != 1 || !again.Transfers[0].delivered() {
		t.Fatal("state lost", err)
	}
	a.want(200, "DELETE", "/api/transfers/"+m["id"].(string), "")
	if es, _ := os.ReadDir(filepath.Join(s.dir, "waiting")); len(es) != 0 {
		t.Fatal("waiting copy left behind")
	}
}

func TestDownloads(t *testing.T) {
	s, pc := setup(t)
	a, id := phone(t, s, "iPhone")
	_, f := pc.send(id, "x.html", "<script>")
	w := a.do("GET", "/f/"+f+"?view", "")
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatal("HTML can run in the page", w.Header())
	}
	_, f = pc.send(id, "Çağrı 😀.jpg", "0123456789")
	w = a.do("GET", "/f/"+f+"?view", "", "Range", "bytes=2-4")
	if w.Code != 206 || w.Body.String() != "234" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "inline; filename*=utf-8''") {
		t.Fatal(w.Code, w.Body, w.Header())
	}
	m := pc.want(200, "POST", "/api/transfers", fmt.Sprintf(`{"to":%q,"files":[{"name":"a.txt","size":1},{"name":"A.txt","size":1}]}`, id))
	for _, x := range m["files"].([]any) {
		pc.want(200, "PUT", "/api/files/"+x.(string)+"?offset=0", "z")
	}
	w = a.do("GET", "/z/"+m["id"].(string), "")
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(z.File) != 2 || strings.EqualFold(z.File[0].Name, z.File[1].Name) {
		t.Fatal(err)
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"": "file", "..": "file", "CON": "_CON", "con.txt": "_con.txt", "com1.log": "_com1.log", "a:b.txt": "a_b.txt",
		"x\u202Egpj.exe": "xgpj.exe", "dot. ": "dot", "IMG_1.HEIC": "IMG_1.HEIC", "çığ.pdf": "çığ.pdf", "../../a": ".._.._a",
	} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
	if n := safeName(strings.Repeat("ş", 300) + ".jpeg"); len(n) > 180 || !strings.HasSuffix(n, ".jpeg") {
		t.Error(n)
	}
}
