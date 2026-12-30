// Toss: send files and text between a Windows PC, iPhone and iPad over your own Wi-Fi.
package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const firstPort = 4747

func main() {
	background := flag.Bool("background", false, "start without opening the window")
	firewall := flag.Bool("firewall", false, "add the Windows Firewall rule and exit (needs administrator)")
	dataDir := flag.String("data", "", "folder for app data (default: per-user app data)")
	folder := flag.String("folder", "", `folder for received files (default: Downloads\Toss)`)
	flag.Parse()
	if *firewall {
		if err := addFirewallRule(); err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(*background, *dataDir, *folder); err != nil {
		showError("Toss couldn't start.\n\n" + err.Error())
		os.Exit(1)
	}
}

func run(background bool, dataDir, folder string) error {
	if dataDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		dataDir = filepath.Join(base, "Toss")
	}
	if folder == "" {
		folder = filepath.Join(downloadsDir(), "Toss")
	}
	var ln net.Listener
	var port int
	for port = firstPort; port < firstPort+10; port++ {
		url := fmt.Sprintf("http://127.0.0.1:%d/", port)
		if alreadyRunning(url) {
			if !background {
				openWindow(url)
			}
			return nil
		}
		var err error
		if ln, err = net.Listen("tcp4", fmt.Sprintf(":%d", port)); err == nil {
			break
		}
	}
	if ln == nil {
		return fmt.Errorf("ports %d to %d are all in use by other apps", firstPort, firstPort+9)
	}
	store, err := openStore(dataDir, folder)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	s := &Server{Store: store, port: port, quit: func() { close(done) }}
	go func() {
		// Also re-reads the network, so the QR code follows a Wi-Fi change.
		last := fmt.Sprint(addresses())
		swept := time.Now()
		for range time.Tick(5 * time.Second) {
			now := fmt.Sprint(addresses())
			s.mu.Lock()
			if now != last {
				last = now
				s.notify()
			}
			if time.Since(swept) > time.Hour {
				swept = time.Now()
				s.sweep()
				s.changed()
			}
			s.mu.Unlock()
		}
	}()
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(ln) }()
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	fmt.Println("Toss is running at", url)
	if !background {
		openWindow(url)
	}
	select {
	case err := <-errs:
		return err
	case <-done:
		s.mu.Lock() // never cut a state write in half
		s.save()
		return srv.Close()
	}
}

func alreadyRunning(url string) bool {
	c := http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	r, err := c.Get(url + "api/hello")
	if err != nil {
		return false
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(r.Body, 16))
	return string(b) == "toss"
}
