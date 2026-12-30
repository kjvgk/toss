package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	pcID      = "pc"
	retention = 3 * 24 * time.Hour // how long files wait for a phone or tablet
)

type Device struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Token    string    `json:"token"`
	LastSeen time.Time `json:"lastSeen"`
}

type File struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Received int64  `json:"received"`
	Path     string `json:"path"`
	Done     bool   `json:"done"`
	Fetched  bool   `json:"fetched"`

	mu sync.Mutex // held while bytes are being written
}

type Transfer struct {
	ID       string    `json:"id"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Text     string    `json:"text"`
	Files    []*File   `json:"files"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	Seen     bool      `json:"seen"`
	HideFrom bool      `json:"hideFrom"`
	HideTo   bool      `json:"hideTo"`
}

func (t *Transfer) complete() bool {
	for _, f := range t.Files {
		if !f.Done {
			return false
		}
	}
	return true
}

func (t *Transfer) delivered() bool {
	if t.To == pcID {
		return t.complete()
	}
	if len(t.Files) == 0 {
		return t.Seen
	}
	for _, f := range t.Files {
		if !f.Fetched {
			return false
		}
	}
	return true
}

type Store struct {
	mu        sync.Mutex
	Devices   []*Device   `json:"devices"`
	Transfers []*Transfer `json:"transfers"`

	dir       string // app data: state and files waiting for pickup
	downloads string // where files sent to this PC end up

	subs map[chan struct{}]string // open pages and the device they belong to

	pairKey, pairCode string
	badCodes          int
	lockedUntil       time.Time
	handoffs          map[string]handoff
}

type handoff struct {
	device  string
	expires time.Time
}

func openStore(dir, downloads string) (*Store, error) {
	s := &Store{dir: dir, downloads: downloads, subs: map[chan struct{}]string{}, handoffs: map[string]handoff{}}
	if err := os.MkdirAll(filepath.Join(dir, "waiting"), 0o700); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		if err := json.Unmarshal(b, s); err != nil {
			// Keep the damaged file for inspection and start clean.
			os.Rename(filepath.Join(dir, "state.json"), filepath.Join(dir, "state.damaged.json"))
			s.Devices, s.Transfers = nil, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.device(pcID) == nil {
		name, _ := os.Hostname()
		if name == "" {
			name = "Windows PC"
		}
		s.Devices = append([]*Device{{ID: pcID, Name: name, Kind: "pc", Token: newID(32)}}, s.Devices...)
	}
	s.rotatePairing()
	s.sweep()
	s.save()
	return s, nil
}

func newID(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) rotatePairing() {
	n, _ := rand.Int(rand.Reader, big.NewInt(1000000))
	s.pairKey, s.pairCode, s.badCodes = newID(16), fmt.Sprintf("%06d", n), 0
}

// save writes state atomically. Callers hold s.mu.
func (s *Store) save() {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return
	}
	p := filepath.Join(s.dir, "state.json")
	if os.WriteFile(p+".tmp", b, 0o600) == nil {
		os.Rename(p+".tmp", p)
	}
}

// notify tells every open page to refresh. Callers hold s.mu.
func (s *Store) notify() {
	for c := range s.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (s *Store) changed() { s.save(); s.notify() }

func (s *Store) device(id string) *Device {
	for _, d := range s.Devices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (s *Store) transfer(id string) *Transfer {
	for _, t := range s.Transfers {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func (s *Store) file(id string) (*Transfer, *File) {
	for _, t := range s.Transfers {
		for _, f := range t.Files {
			if f.ID == id {
				return t, f
			}
		}
	}
	return nil, nil
}

func (s *Store) waitingPath(f *File) string { return filepath.Join(s.dir, "waiting", f.ID) }

// drop forgets a transfer and any copy waiting for pickup.
// Files already saved to Downloads are never touched. Callers hold s.mu.
func (s *Store) drop(t *Transfer) {
	for i, x := range s.Transfers {
		if x == t {
			s.Transfers = append(s.Transfers[:i:i], s.Transfers[i+1:]...)
			break
		}
	}
	for _, f := range t.Files {
		os.Remove(s.waitingPath(f))
	}
}

// sweep removes old entries and stray files. Callers hold s.mu (or own s).
func (s *Store) sweep() {
	for _, t := range append([]*Transfer(nil), s.Transfers...) {
		age := time.Since(t.Updated)
		if age > retention || (!t.complete() && age > 6*time.Hour) {
			s.drop(t)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(s.dir, "waiting"))
	for _, e := range entries {
		if _, f := s.file(e.Name()); f == nil {
			os.Remove(filepath.Join(s.dir, "waiting", e.Name()))
		}
	}
}

// finish marks a fully received file done, moving it to Downloads if it is for
// this PC. Called with f.mu held and s.mu not held.
func (s *Store) finish(t *Transfer, f *File) error {
	src, dst := s.waitingPath(f), s.waitingPath(f)
	if t.To == pcID {
		var err error
		if dst, err = moveToFolder(src, s.downloads, f.Name); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f.Path, f.Done, t.Updated = dst, true, time.Now()
	s.changed()
	return nil
}

// moveToFolder moves src into dir without ever replacing an existing file.
func moveToFolder(src, dir, name string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		dst := filepath.Join(dir, name)
		if i > 1 {
			dst = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		}
		// Claim the name first so two arrivals cannot pick the same one.
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		out.Close()
		if os.Rename(src, dst) == nil {
			return dst, nil
		}
		// Different drive: copy instead.
		if err := copyFile(src, dst); err != nil {
			os.Remove(dst)
			return "", err
		}
		os.Remove(src)
		return dst, nil
	}
	return "", errors.New("too many files with the same name")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

var reserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true}

// safeName turns anything a device sends into a plain file name valid on Windows.
func safeName(name string) string {
	name = strings.ToValidUTF8(name, "_")
	name = strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(`<>:"/\|?*`, r):
			return '_'
		case unicode.IsControl(r), r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return -1 // includes text-direction tricks that disguise extensions
		}
		return r
	}, name)
	name = strings.TrimRight(strings.TrimSpace(name), ". ")
	if len(name) > 180 {
		ext := filepath.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		cut := 180 - len(ext)
		for cut > 0 && !utf8.RuneStart(name[cut]) {
			cut--
		}
		name = name[:cut] + ext
	}
	if name == "" {
		return "file"
	}
	stem := strings.ToUpper(strings.TrimSpace(strings.SplitN(name, ".", 2)[0]))
	port := len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '0' && stem[3] <= '9'
	if reserved[stem] || port {
		name = "_" + name
	}
	return name
}

func cleanLabel(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}
