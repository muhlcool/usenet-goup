package nntp

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testFile(t *testing.T, size int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "daten.bin")
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVerifyFindsAllAndMissing(t *testing.T) {
	srv := newFakeServer(t, 8)
	f := testFile(t, 2*1024*1024)
	cfg := ServerConfig{Host: "127.0.0.1", Port: srv.port(), TLSMode: "off", Connections: 4, MaxRetries: 2, Newsgroup: "alt.test"}
	res, err := UploadFiles(context.Background(), cfg, []string{f}, true, 12, func(string) {}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := MessageIDs(res.NZBFiles)
	if len(ids) < 2 {
		t.Fatalf("zu wenige Segmente: %d", len(ids))
	}

	v, err := VerifyArticles(context.Background(), cfg, ids, 0, func(string) {})
	if err != nil || len(v.Missing) != 0 || v.Checked != len(ids) {
		t.Fatalf("alle vorhanden erwartet: %+v %v", v, err)
	}

	// Ein Teil fehlt dauerhaft, eins taucht erst bei der zweiten Prüfung auf (Server-Verzögerung).
	srv.mu.Lock()
	delete(srv.articles, ids[0])
	srv.hidden[ids[1]] = 1
	srv.mu.Unlock()
	var logs []string
	v, err = VerifyArticles(context.Background(), cfg, ids, 50*time.Millisecond, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Missing) != 1 || v.Missing[0] != ids[0] {
		t.Fatalf("erwartet genau %s fehlend, got %v", ids[0], v.Missing)
	}
	if len(logs) == 0 {
		t.Fatal("Hinweis auf erneute Prüfung fehlt")
	}
}

// Viele Artikel: gebündelte Abfrage (Pipelining) über mehrere Verbindungen.
func TestVerifyManyIDsBatched(t *testing.T) {
	srv := newFakeServer(t, 8)
	var ids []string
	srv.mu.Lock()
	for i := 0; i < 1050; i++ {
		id := generateMsgID()
		ids = append(ids, id)
		srv.articles[id] = nil
	}
	srv.mu.Unlock()
	cfg := ServerConfig{Host: "127.0.0.1", Port: srv.port(), TLSMode: "off", Connections: 20, Newsgroup: "alt.test"}
	v, err := VerifyArticles(context.Background(), cfg, ids, 0, func(string) {})
	if err != nil || len(v.Missing) != 0 {
		t.Fatalf("got %+v %v", v, err)
	}
	if n := srv.stats.Load(); n != int64(len(ids)) {
		t.Fatalf("erwartet %d STAT-Befehle, got %d", len(ids), n)
	}
	if bad, err := VerifyArticles(context.Background(), cfg, []string{"a>\r\nQUIT"}, 0, func(string) {}); err == nil {
		t.Fatalf("ungültige Message-ID muss abgelehnt werden: %+v", bad)
	}
}

// Eine endlos lange Antwortzeile darf keinen unbegrenzten Speicher belegen.
func TestOverlongServerLineRejected(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write(append([]byte("200 "), bytes.Repeat([]byte("a"), 200*1024)...))
		_, _ = c.Write([]byte("\r\n"))
	}()
	res := TestConnection(ServerConfig{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, TLSMode: "off", Connections: 1})
	if res.Success || !strings.Contains(res.Error, "zu lang") {
		t.Fatalf("erwartet Fehler 'zu lang', got %+v", res.Error)
	}
}

func shortRetryWaits(t *testing.T, n int) {
	old := retryWaits
	retryWaits = make([]time.Duration, n)
	for i := range retryWaits {
		retryWaits[i] = 20 * time.Millisecond
	}
	t.Cleanup(func() { retryWaits = old })
}

func writeRandom(t *testing.T, size int) string {
	p := filepath.Join(t.TempDir(), "film.bin")
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i * 7)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Kurze Störung (alle Verbindungen brechen ab): der Upload wartet und macht von selbst weiter.
func TestUploadSurvivesOutage(t *testing.T) {
	shortRetryWaits(t, 5)
	srv := newFakeServer(t, 10)
	srv.outage.Store(30) // die ersten 30 POST-Versuche scheitern
	f := writeRandom(t, 6*DefaultSegmentKB*1024)
	cfg := ServerConfig{Host: "127.0.0.1", Port: srv.port(), TLSMode: "off", Connections: 3, MaxRetries: 2, Newsgroup: "alt.test"}
	var logs []string
	res, err := UploadFiles(context.Background(), cfg, []string{f}, true, 12, func(s string) { logs = append(logs, s) }, nil, nil)
	if err != nil {
		t.Fatalf("Upload hätte nach der Störung weiterlaufen müssen: %v\n%s", err, strings.Join(logs, "\n"))
	}
	if n := len(MessageIDs(res.NZBFiles)); n != 6 {
		t.Fatalf("%d Segmente, erwartet 6", n)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "Upload stockt") {
		t.Fatal("Wartepause wurde nicht protokolliert")
	}
}

// Abgebrochener Upload: ein neuer Start sendet nur die fehlenden Segmente und die NZB ist vollständig.
func TestUploadResumeSendsOnlyMissing(t *testing.T) {
	shortRetryWaits(t, 1)
	srv := newFakeServer(t, 10)
	srv.maxStore.Store(4) // Server "fällt aus", nachdem 4 Artikel angekommen sind
	f := writeRandom(t, 10*DefaultSegmentKB*1024)
	cfg := ServerConfig{Host: "127.0.0.1", Port: srv.port(), TLSMode: "off", Connections: 1, MaxRetries: 1, Newsgroup: "alt.test"}
	resume := &UploadResume{}
	if _, err := UploadFilesResumable(context.Background(), cfg, []string{f}, []string{"Tarnname"}, true, 12, func(string) {}, nil, nil, resume); err == nil {
		t.Fatal("erster Versuch hätte scheitern müssen")
	}
	if resume.Done() != 4 {
		t.Fatalf("Stand: %d Segmente, erwartet 4", resume.Done())
	}
	srv.maxStore.Store(0) // Server wieder da
	var logs []string
	res, err := UploadFilesResumable(context.Background(), cfg, []string{f}, []string{"anderer"}, true, 12, func(s string) { logs = append(logs, s) }, nil, nil, resume)
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	stored := len(srv.articles)
	srv.mu.Unlock()
	if stored != 10 {
		t.Fatalf("Server hat %d Artikel, erwartet 10 (keine doppelten Uploads)", stored)
	}
	if ids := MessageIDs(res.NZBFiles); len(ids) != 10 {
		t.Fatalf("NZB hat %d Segmente, erwartet 10", len(ids))
	}
	if !strings.Contains(strings.Join(logs, "\n"), "4 Segmente sind schon auf dem Server, 6 fehlen") {
		t.Fatalf("Fortsetzung nicht protokolliert:\n%s", strings.Join(logs, "\n"))
	}
	// Gleicher Tarnname wie beim ersten Versuch, sonst passen die Teile nicht zusammen.
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, raw := range srv.raw {
		if strings.Contains(raw, "anderer") {
			t.Fatal("Fortsetzung hat einen neuen Dateinamen benutzt")
		}
	}
}

// Falsches Passwort: kein endloses Warten, sofort abbrechen.
func TestUploadAuthErrorIsFatal(t *testing.T) {
	shortRetryWaits(t, 5)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Write([]byte("200 hi\r\n"))
				buf := make([]byte, 256)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("481 wrong password\r\n"))
			}()
		}
	}()
	f := writeRandom(t, 1024)
	cfg := ServerConfig{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, TLSMode: "off", Connections: 2, MaxRetries: 3, Newsgroup: "alt.test", Username: "u", Password: "p"}
	var logs []string
	_, err = UploadFiles(context.Background(), cfg, []string{f}, false, 0, func(s string) { logs = append(logs, s) }, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "Auth") {
		t.Fatalf("erwartet Auth-Fehler, got %v", err)
	}
	if strings.Contains(strings.Join(logs, "\n"), "Upload stockt") {
		t.Fatal("bei falschem Login darf nicht gewartet werden")
	}
}
