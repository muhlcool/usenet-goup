package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"usenet-goup/internal/archiver"
	"usenet-goup/internal/config"
	"usenet-goup/internal/nntp"
	"usenet-goup/internal/par2"
	"usenet-goup/internal/sysproc"
)

func TestUseCLIStrictOnWindows(t *testing.T) {
	cases := []struct {
		goos string
		args []string
		want bool
	}{
		{"windows", []string{"--help"}, false}, // Fenster-Datei ignoriert Parameter
		{"windows", nil, false},
		{"linux", nil, false},
		{"linux", []string{"x"}, true},
		{"darwin", []string{"--config"}, true},
	}
	for _, c := range cases {
		if got := useCLI(c.goos, c.args); got != c.want {
			t.Errorf("useCLI(%s, %v) = %v", c.goos, c.args, got)
		}
	}
	old := cliOnly
	cliOnly = "1"
	defer func() { cliOnly = old }()
	if !useCLI("windows", nil) {
		t.Fatal("CLI-Datei muss immer Kommandozeile sein (ohne Parameter: Hilfe)")
	}
}

func TestCLIArgsDropsMacProcessSerial(t *testing.T) {
	if got := cliArgs([]string{"-psn_0_12345"}); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestParseCLI(t *testing.T) {
	o := parseCLI([]string{"--direct", "--ask-password", "--out=/x", "--lang", "en", "--nfo", "a.nfo", "Mein Ordner"})
	if o.errDE != "" || !o.direct || !o.askPassword || o.out != "/x" || o.lang != "en" || o.nfo != "a.nfo" || o.path != "Mein Ordner" {
		t.Fatalf("falsch gelesen: %+v", o)
	}
	bad := [][]string{
		{"--direct", "--pack", "x"},
		{"--ask-password", "x"},
		{"a", "b"},
		{"--lang", "fr", "x"},
		{"--out"},
		{"--password", "geheim", "x"}, // Passwörter gibt es nie als Parameter
		{"--config", "x"},
	}
	for _, args := range bad {
		if o := parseCLI(args); o.errDE == "" || o.errEN == "" {
			t.Errorf("%v muss abgelehnt werden (de+en)", args)
		}
	}
}

// runCLIEnv: Kommandozeile gegen die Test-Umgebung mit nachgebautem Upload.
func runCLIEnv(e *testEnv, stdin string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := runCLI(e.a, args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func saveTestConfig(t *testing.T, e *testEnv) {
	t.Helper()
	cfg := config.Default()
	cfg.Host, cfg.Port, cfg.Newsgroup = "news.example", 563, "alt.test"
	cfg.Engine, cfg.PartSizeMB, cfg.Par2Pct = "native", 1, 0
	cfg.NzbOutDir = filepath.Join(e.dir, "out")
	cfg.NoPostingTemplate = true
	if err := e.a.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestCLIHelpVersionUsage(t *testing.T) {
	e := newTestEnv(t)
	if code, out, _ := runCLIEnv(e, "", "--help"); code != exitOK || !strings.Contains(out, "Exit-Codes") {
		t.Fatalf("help: %d %q", code, out)
	}
	if code, out, _ := runCLIEnv(e, "", "--help", "--lang", "en"); code != exitOK || !strings.Contains(out, "Exit codes") {
		t.Fatalf("help en: %d", code)
	}
	if code, out, _ := runCLIEnv(e, "", "--version"); code != exitOK || !strings.Contains(out, version) {
		t.Fatalf("version: %d %q", code, out)
	}
	if code, _, errOut := runCLIEnv(e, "", "--gibtsnicht"); code != exitUsage || errOut == "" {
		t.Fatalf("falscher Aufruf: %d", code)
	}
	if code, _, _ := runCLIEnv(e, ""); code != exitUsage {
		t.Fatalf("ohne Pfad: %d", code)
	}
	if code, _, _ := runCLIEnv(e, "", e.src); code != exitNoConfig {
		t.Fatalf("ohne Einstellungen: %d", code)
	}
	if code, _, _ := runCLIEnv(e, "", "--test"); code != exitNoConfig {
		t.Fatalf("--test ohne Einstellungen: %d", code)
	}
}

func TestCLIConfigScriptedAndValidated(t *testing.T) {
	e := newTestEnv(t)
	// Feste Programm-Ausstattung, egal was auf dem Testrechner installiert ist.
	detectEngines = func() []archiver.AvailableEngine {
		return []archiver.AvailableEngine{{ID: archiver.EngineNative, Name: "split", Default: true}}
	}
	detectPar2Engines = func() []par2.AvailablePar2Engine {
		return []par2.AvailablePar2Engine{{ID: par2.EngineTurbo, Name: "par2", Path: "par2"}}
	}
	defer func() { detectEngines, detectPar2Engines = archiver.DetectEngines, par2.DetectPar2Engines }()
	// Ungültige Eingaben werden erneut abgefragt (Port 99999, Verbindungen 0, Modus 3).
	in := strings.Join([]string{
		"en", "news.example", "99999", "563", "0", "8", "user", "geheim", "alt.test", "y", "y",
		"3", "1", "split", "5", "", "15", "y", "30", "y", "20", "n", "-", "y", "n",
	}, "\n") + "\n"
	code, out, _ := runCLIEnv(e, in, "--config")
	if code != exitOK {
		t.Fatalf("config: %d\n%s", code, out)
	}
	if !strings.Contains(out, "Please enter a number from 1 to 65535.") || !strings.Contains(out, "Please enter 1 or 2.") {
		t.Fatalf("Fehleingaben nicht erneut abgefragt:\n%s", out)
	}
	if strings.Contains(out, "geheim") {
		t.Fatal("Passwort darf nie ausgegeben werden")
	}
	cfg, err := e.a.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "news.example" || cfg.Port != 563 || cfg.Connections != 8 || cfg.Password != "geheim" ||
		cfg.Language != "en" || cfg.PartSizeMB != 5 || cfg.Par2Pct != 15 || cfg.PasswordLength != 30 ||
		cfg.ObfuscationLength != 20 || !cfg.NoPostingTemplate || cfg.Engine != "native" {
		t.Fatalf("falsch gespeichert: %+v", cfg)
	}
	raw, _ := os.ReadFile(e.a.configPath)
	if bytes.Contains(raw, []byte("geheim")) {
		t.Fatal("Passwort im Klartext in config.json")
	}
	// Nur Enter: alle Werte bleiben, Passwort bleibt erhalten, danach Verbindungstest.
	tested := false
	testConn = func(cfg nntp.ServerConfig) nntp.TestResult {
		tested = true
		return nntp.TestResult{Success: true, ConnNote: "ok"}
	}
	defer func() { testConn = nntp.TestConnection }()
	code, _, _ = runCLIEnv(e, strings.Repeat("\n", 40), "--config")
	if c2, _ := e.a.loadConfig(); code != exitOK || !tested || c2.Password != "geheim" || c2.Host != "news.example" {
		t.Fatalf("Enter muss Werte behalten: %d %+v", code, c2)
	}
	// Eingabe endet vorzeitig (wie Strg+D): nichts speichern.
	before, _ := os.ReadFile(e.a.configPath)
	if code, _, _ := runCLIEnv(e, "de\nanderer.host\n", "--config"); code != exitInterrupts {
		t.Fatalf("Abbruch: %d", code)
	}
	if after, _ := os.ReadFile(e.a.configPath); !bytes.Equal(before, after) {
		t.Fatal("abgebrochene Eingabe hat gespeichert")
	}
}

func TestCLIUploadSuccessAndSummary(t *testing.T) {
	e := newTestEnv(t)
	saveTestConfig(t, e)
	code, out, errOut := runCLIEnv(e, "", "--lang", "en", e.src)
	if code != exitOK {
		t.Fatalf("upload: %d\n%s\n%s", code, out, errOut)
	}
	nzb := filepath.Join(e.dir, "out", "Der.Film.2024.mkv.nzb")
	if _, err := os.Stat(nzb); err != nil {
		t.Fatal("NZB fehlt")
	}
	if !strings.Contains(out, "── Done ──") || !strings.Contains(out, nzb) {
		t.Fatalf("Zusammenfassung fehlt:\n%s", out)
	}
	if strings.Contains(out, "Starte Job") {
		t.Fatalf("Ausgabe muss englisch sein:\n%s", out)
	}
	if m, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "usenet-goup-*")); len(m) != 0 {
		t.Fatalf("Arbeitsordner/Lebenszeichen nicht aufgeräumt: %v", m)
	}
}

func TestCLIExitCodes(t *testing.T) {
	e := newTestEnv(t)
	saveTestConfig(t, e)
	if code, _, _ := runCLIEnv(e, "", filepath.Join(e.dir, "gibtsnicht")); code != exitInput {
		t.Fatalf("fehlende Quelle: %d", code)
	}
	e.a.verify = func(ctx context.Context, cfg nntp.ServerConfig, ids []string, recheck time.Duration, l func(string)) (nntp.VerifyResult, error) {
		return nntp.VerifyResult{Checked: len(ids), Missing: ids[:1]}, nil
	}
	if code, _, errOut := runCLIEnv(e, "", e.src); code != exitMissing || errOut == "" {
		t.Fatalf("fehlende Teile: %d", code)
	}
	e.a.upload = func(ctx context.Context, cfg nntp.ServerConfig, f []string, n []string, o bool, h int, l func(string), p func(sysproc.ProgressStats), hb func(), _ *nntp.UploadResume) (*nntp.UploadResult, error) {
		return nil, errors.New("Verbindung getrennt")
	}
	if code, _, _ := runCLIEnv(e, "", e.src); code != exitUpload {
		t.Fatalf("Upload-Fehler: %d", code)
	}
	if e.a.dryCache.JobDir != "" {
		t.Fatal("Kommandozeile darf kein Paket liegen lassen")
	}
	// Abbildung der übrigen Fehlerarten
	for kind, want := range map[string]int{"PACK": exitPack, "DISKSPACE": exitPack, "PAR2": exitPar2, "NZB": exitOutput, "X": exitError} {
		if got := exitCodeFor(&jobError{kind: kind, err: errors.New("x")}); got != want {
			t.Errorf("%s: %d, erwartet %d", kind, got, want)
		}
	}
}

func TestCLIDirectAskPasswordFromStdin(t *testing.T) {
	e := newTestEnv(t)
	saveTestConfig(t, e)
	code, out, _ := runCLIEnv(e, "Mein-Archiv-PW\n", "--direct", "--ask-password", e.src)
	if code != exitOK || !strings.Contains(out, "Passwort: Mein-Archiv-PW") {
		t.Fatalf("vorhandenes Passwort: %d\n%s", code, out)
	}
}

func TestCleanupSkipsLiveJobDir(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "usenet-goup-live")
	dead := filepath.Join(root, "usenet-goup-dead")
	_ = os.Mkdir(live, 0o700)
	_ = os.Mkdir(dead, 0o700)
	markLive(live)
	stale := dead + liveSuffix
	_ = os.WriteFile(stale, nil, 0o600)
	old := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(stale, old, old)
	_ = os.WriteFile(filepath.Join(root, "usenet-goup-gone"+liveSuffix), nil, 0o600)
	_ = os.Chtimes(filepath.Join(root, "usenet-goup-gone"+liveSuffix), old, old)

	cleanupOrphansIn(root, "")
	if _, err := os.Stat(live); err != nil {
		t.Fatal("laufender Job wurde weggeräumt")
	}
	if _, err := os.Stat(dead); err == nil {
		t.Fatal("verwaister Ordner mit altem Lebenszeichen blieb liegen")
	}
	if m, _ := filepath.Glob(filepath.Join(root, "*"+liveSuffix)); len(m) != 1 {
		t.Fatalf("nur das frische Lebenszeichen darf bleiben: %v", m)
	}
}

func TestSafeTermStripsEscapes(t *testing.T) {
	if got := safeTerm("a\x1b[2Jb\r\nc\u009b"); got != "a?[2Jb?\nc?" {
		t.Fatalf("got %q", got)
	}
}

// Tippfehler bei --out/--nfo: Abbruch vor dem Upload, nicht hinterher.
func TestCLIOutAndNfoTyposStopEarly(t *testing.T) {
	e := newTestEnv(t)
	saveTestConfig(t, e)
	if code, _, _ := runCLIEnv(e, "", "--out", filepath.Join(e.dir, "gibtsnicht"), e.src); code != exitInput || e.uploads.Load() != 0 {
		t.Fatalf("--out: %d, uploads %d", code, e.uploads.Load())
	}
	if code, _, _ := runCLIEnv(e, "", "--nfo", filepath.Join(e.dir, "x.nfo"), e.src); code != exitInput || e.uploads.Load() != 0 {
		t.Fatalf("--nfo: %d", code)
	}
}

func TestCLICleansOnlyLongDeadJobs(t *testing.T) {
	root := t.TempDir()
	dead := filepath.Join(root, "usenet-goup-dead")
	recent := filepath.Join(root, "usenet-goup-recent")
	unmarked := filepath.Join(root, "usenet-goup-unmarked")
	for _, d := range []string{dead, recent, unmarked} {
		_ = os.Mkdir(d, 0o700)
	}
	_ = os.WriteFile(dead+liveSuffix, nil, 0o600)
	_ = os.WriteFile(recent+liveSuffix, nil, 0o600)
	old := time.Now().Add(-25 * time.Hour)
	_ = os.Chtimes(dead+liveSuffix, old, old)
	recentTime := time.Now().Add(-3 * time.Hour) // z. B. Rechner im Standby
	_ = os.Chtimes(recent+liveSuffix, recentTime, recentTime)

	if n := cleanupStaleMarked(root); n != 1 {
		t.Fatalf("erwartet 1 entfernt, got %d", n)
	}
	if _, err := os.Stat(dead); err == nil {
		t.Fatal("toter Job blieb liegen")
	}
	for _, d := range []string{recent, unmarked} {
		if _, err := os.Stat(d); err != nil {
			t.Fatalf("%s durfte nicht entfernt werden", d)
		}
	}
}
