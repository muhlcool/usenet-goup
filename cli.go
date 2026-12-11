package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"usenet-goup/internal/archiver"
	"usenet-goup/internal/config"
	"usenet-goup/internal/nntp"
	"usenet-goup/internal/par2"
	"usenet-goup/internal/sysproc"
)

// cliOnly wird nur für die Windows-Kommandozeilen-Datei gesetzt (-ldflags "-X main.cliOnly=1").
var cliOnly string

// useCLI: Unter Windows strikt getrennt (Fenster-Datei nie Kommandozeile, CLI-Datei immer).
// Unter Linux/macOS entscheiden die Parameter: ohne Parameter startet die Weboberfläche.
func useCLI(goos string, args []string) bool {
	if cliOnly != "" {
		return true
	}
	return goos != "windows" && len(args) > 0
}

// Exit-Codes (auch in --help und README dokumentiert).
const (
	exitOK         = 0
	exitError      = 1
	exitUsage      = 2
	exitMissing    = 3
	exitNoConfig   = 4
	exitInput      = 5
	exitPack       = 6
	exitPar2       = 7
	exitLogin      = 8
	exitUpload     = 9
	exitOutput     = 10
	exitInterrupts = 130
)

type cliOptions struct {
	config, test, help, version      bool
	direct, pack, dryRun, noTemplate bool
	askPassword                      bool
	lang, out, nfo, path             string
	errDE, errEN                     string // Aufruffehler
}

// parseCLI liest die Parameter. Werte mit "--name wert" oder "--name=wert".
func parseCLI(args []string) cliOptions {
	var o cliOptions
	fail := func(de, en string) cliOptions {
		o.errDE, o.errEN = de, en
		return o
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, val, hasVal := strings.Cut(arg, "=")
		takeValue := func() (string, bool) {
			if hasVal {
				return val, true
			}
			if i+1 < len(args) {
				i++
				return args[i], true
			}
			return "", false
		}
		switch name {
		case "--config":
			o.config = true
		case "--test":
			o.test = true
		case "--help", "-h", "/?":
			o.help = true
		case "--version":
			o.version = true
		case "--direct":
			o.direct = true
		case "--pack":
			o.pack = true
		case "--dry-run":
			o.dryRun = true
		case "--no-template":
			o.noTemplate = true
		case "--ask-password":
			o.askPassword = true
		case "--lang", "--out", "--nfo":
			v, ok := takeValue()
			if !ok || strings.TrimSpace(v) == "" {
				return fail("Bei "+name+" fehlt der Wert.", "Missing value for "+name+".")
			}
			switch name {
			case "--lang":
				if v != "de" && v != "en" {
					return fail("--lang erlaubt nur de oder en.", "--lang only allows de or en.")
				}
				o.lang = v
			case "--out":
				o.out = v
			case "--nfo":
				o.nfo = v
			}
		default:
			if strings.HasPrefix(arg, "-") {
				return fail("Unbekannter Parameter: "+arg, "Unknown option: "+arg)
			}
			if o.path != "" {
				return fail("Bitte nur einen Pfad angeben (Pfade mit Leerzeichen in Anführungszeichen setzen).",
					"Please give only one path (put paths with spaces in quotes).")
			}
			o.path = arg
		}
	}
	switch {
	case o.direct && o.pack:
		return fail("--direct und --pack schließen sich aus.", "--direct and --pack cannot be combined.")
	case o.askPassword && !o.direct:
		return fail("--ask-password gibt es nur zusammen mit --direct.", "--ask-password only works together with --direct.")
	case (o.config || o.test || o.help || o.version) && o.path != "":
		return fail("--config, --test, --help und --version erwarten keinen Pfad.", "--config, --test, --help and --version take no path.")
	}
	return o
}

// cli bündelt Ein- und Ausgabe einer Kommandozeilen-Sitzung.
type cli struct {
	a       *app
	in      *bufio.Reader
	inFile  *os.File // nur für verdeckte Eingabe (nil in Tests)
	out     io.Writer
	errOut  io.Writer
	outTerm bool // Ausgabe geht in ein Terminal: Fortschritt in einer Zeile
	lang    string

	mu       sync.Mutex
	barLen   int       // Länge der gerade angezeigten Fortschrittszeile
	lastDraw time.Time // Drosselung der Fortschrittsanzeige
}

func (c *cli) t(de, en string) string {
	if c.lang == "en" {
		return en
	}
	return de
}

// say gibt eine Zeile aus (und löscht vorher eine Fortschrittszeile).
func (c *cli) say(de, en string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearBarLocked()
	fmt.Fprintln(c.out, safeTerm(c.t(de, en)))
}

func (c *cli) sayErr(de, en string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearBarLocked()
	fmt.Fprintln(c.errOut, safeTerm(c.t(de, en)))
}

// safeTerm entfernt Steuerzeichen (z. B. ANSI-Escape-Sequenzen aus Datei- oder Ordnernamen),
// damit fremde Namen das Terminal nicht umfärben, Zeilen überschreiben o. Ä.
func safeTerm(s string) string {
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || (r >= 0x7f && r <= 0x9f) {
			return '?'
		}
		return r
	}, s)
}

// logLine: Meldungen des Ablaufs (deutsch erzeugt), in der gewählten Sprache.
func (c *cli) logLine(msg string) {
	c.say(msg, toEN(msg))
}

func (c *cli) clearBarLocked() {
	if c.barLen > 0 {
		fmt.Fprint(c.out, "\r"+strings.Repeat(" ", c.barLen)+"\r")
		c.barLen = 0
	}
}

// progress: im Terminal eine sich aktualisierende Zeile, sonst alle 10 s eine normale Zeile.
func (c *cli) progress(s sysproc.ProgressStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !s.Active {
		c.clearBarLocked()
		return
	}
	every := 250 * time.Millisecond
	if !c.outTerm {
		every = 10 * time.Second
	}
	if time.Since(c.lastDraw) < every {
		return
	}
	c.lastDraw = time.Now()

	pct := max(0, min(s.Percent, 100))
	filled := int(pct / 5)
	line := fmt.Sprintf("[%s%s] %5.1f %%", strings.Repeat("#", filled), strings.Repeat("-", 20-filled), pct)
	switch s.Phase {
	case "pack":
		line += fmt.Sprintf(" | %s | %.1f MB/s | %.0f/%.0f MB", c.t("Packen", "Packing"), s.BruttoMBs, s.UploadedNetMB, s.TotalNetMB)
	case "par2":
		line += fmt.Sprintf(" | PAR2 | %.1f MB/s", s.BruttoMBs)
	default:
		line += fmt.Sprintf(" | %.1f MB/s | %d/%d %s", s.NettoMBs, s.CompletedSegs, s.TotalSegs, c.t("Segmente", "segments"))
	}
	if c.outTerm {
		pad := ""
		if n := c.barLen - len(line); n > 0 {
			pad = strings.Repeat(" ", n)
		}
		fmt.Fprint(c.out, "\r"+line+pad)
		c.barLen = len(line)
		return
	}
	fmt.Fprintln(c.out, line)
}

// runCLI ist der Einstieg der Kommandozeile; liefert den Exit-Code.
func runCLI(a *app, args []string, in io.Reader, out, errOut io.Writer) int {
	o := parseCLI(args)
	c := &cli{a: a, in: bufio.NewReader(in), out: out, errOut: errOut, lang: "de"}
	if f, ok := in.(*os.File); ok && isTerminal(f) {
		c.inFile = f
	}
	if f, ok := out.(*os.File); ok {
		c.outTerm = isTerminal(f)
	}
	// Hinweise beim Laden erst ausgeben, wenn die Sprache feststeht.
	var early []string
	a.broker.sink = func(msg string) { early = append(early, msg) }
	cfg, cfgErr := a.loadConfig()
	if cfg.Language == "en" {
		c.lang = "en"
	}
	if o.lang != "" {
		c.lang = o.lang
	}
	a.broker.sink = c.logLine
	a.broker.progressSink = c.progress
	for _, msg := range early {
		c.logLine(msg)
	}

	switch {
	case o.errDE != "":
		c.sayErr(o.errDE, o.errEN)
		c.sayErr("Hilfe: usenet-goup --help", "Help: usenet-goup --help")
		return exitUsage
	case o.help:
		c.say(helpText("de"), helpText("en"))
		return exitOK
	case o.version:
		c.say("Usenet GoUp "+version, "Usenet GoUp "+version)
		return exitOK
	case cfgErr != nil:
		c.sayErr("Die Einstellungen (config.json) sind beschädigt: "+cfgErr.Error()+". Bitte usenet-goup --config ausführen.",
			"The settings (config.json) are damaged: "+cfgErr.Error()+". Please run usenet-goup --config.")
		return exitNoConfig
	case o.config:
		return c.configure(cfg)
	case o.test:
		if strings.TrimSpace(cfg.Host) == "" {
			c.sayErr("Noch kein Newsserver eingerichtet. Bitte zuerst usenet-goup --config ausführen.",
				"No news server set up yet. Please run usenet-goup --config first.")
			return exitNoConfig
		}
		return c.testConnection(cfg)
	case o.path == "":
		c.say(helpText("de"), helpText("en"))
		return exitUsage
	}
	return c.upload(cfg, o)
}

// --- Hochladen --------------------------------------------------------------

func (c *cli) upload(cfg config.AppConfig, o cliOptions) int {
	if strings.TrimSpace(cfg.Host) == "" {
		c.sayErr("Noch kein Newsserver eingerichtet. Bitte zuerst usenet-goup --config ausführen.",
			"No news server set up yet. Please run usenet-goup --config first.")
		return exitNoConfig
	}
	src, err := filepath.Abs(o.path)
	if err != nil {
		src = o.path
	}
	req := PipelineRequest{JobSettings: cfg.JobSettings, Server: cfg.ServerConfig, SourcePath: src, DryRun: o.dryRun}
	switch {
	case o.direct:
		req.UploadMode = config.UploadModeDirect
	case o.pack:
		req.UploadMode = config.UploadModePack
	}
	if o.noTemplate {
		req.NoPostingTemplate = true
	}
	if o.out != "" {
		if abs, err := filepath.Abs(o.out); err == nil {
			req.NzbOutDir = abs
		} else {
			req.NzbOutDir = o.out
		}
	}
	if o.nfo != "" {
		if abs, err := filepath.Abs(o.nfo); err == nil {
			req.NfoPath = abs
		} else {
			req.NfoPath = o.nfo
		}
		// Tippfehler sofort melden, statt still eine andere NFO zu nehmen.
		if info, err := os.Stat(req.NfoPath); err != nil || !info.Mode().IsRegular() {
			c.sayErr("NFO-Datei nicht gefunden: "+req.NfoPath, "NFO file not found: "+req.NfoPath)
			return exitInput
		}
	}
	if o.askPassword {
		pw, ok := c.readSecret(c.t("Vorhandenes Archiv-Passwort (Eingabe unsichtbar, leer = keins): ",
			"Existing archive password (hidden input, empty = none): "))
		if !ok {
			return exitInterrupts
		}
		req.ExistingPassword = pw
	}
	sanitizeRequest(&req)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 2)
	stopOn := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		// Abmelden ohne nohup/screen: sauber aufräumen statt Arbeitsordner liegen zu lassen.
		// Mit nohup bleibt SIGHUP ignoriert und der Upload läuft weiter.
		stopOn = append(stopOn, syscall.SIGHUP)
	}
	signal.Notify(sigs, stopOn...)
	defer signal.Stop(sigs)
	go func() {
		if _, ok := <-sigs; !ok {
			return
		}
		c.say("Abbruch angefordert — beende laufende Schritte...", "Cancellation requested, stopping running steps...")
		cancel()
		if _, ok := <-sigs; ok {
			os.Exit(exitInterrupts) // zweites Strg+C: sofort beenden
		}
	}()

	if n := cleanupStaleMarked(c.a.workBases()...); n > 0 {
		c.say(fmt.Sprintf("%d alte Arbeitsordner abgebrochener Läufe entfernt.", n),
			fmt.Sprintf("Removed %d old work folders of interrupted runs.", n))
	}

	res, jErr := c.a.runJob(ctx, req)
	c.mu.Lock()
	c.clearBarLocked()
	c.mu.Unlock()

	if jErr != nil {
		// Paket bleibt in der Kommandozeile nicht liegen: der nächste Aufruf ist ein neuer Prozess.
		c.a.dryCache.Clear(true)
		msg := jErr.err.Error()
		if ctx.Err() != nil {
			msg = "Job abgebrochen."
		}
		c.a.broker.Log(fmt.Sprintf("Abbruch (%s): %s", jErr.kind, msg))
		c.a.crashLog.AppendEvent(jErr.kind+"-ERROR", jErr.err.Error())
		if ctx.Err() != nil {
			return exitInterrupts
		}
		return exitCodeFor(jErr)
	}
	if o.dryRun {
		// Bewusst behalten: der Nutzer will das Ergebnis ansehen. Die Weboberfläche räumt es später weg.
		return exitOK
	}
	c.a.dryCache.Clear(true)
	c.printResult(res)
	if n, _ := res["verifyMissing"].(int); n > 0 {
		c.sayErr(fmt.Sprintf("Achtung: %d Teile fehlen laut Prüfung. Einfach denselben Befehl noch einmal starten, dann wird neu hochgeladen.", n),
			fmt.Sprintf("Warning: %d parts are missing according to the check. Simply run the same command again to upload anew.", n))
		return exitMissing
	}
	return exitOK
}

// printResult: kurze Zusammenfassung am Ende (gut zum Kopieren).
func (c *cli) printResult(res map[string]any) {
	c.say("\n── Fertig ──", "\n── Done ──")
	if v, _ := res["nzbPath"].(string); v != "" {
		c.say("  NZB:      "+v, "  NZB:      "+v)
	}
	if v, _ := res["txtPath"].(string); v != "" {
		c.say("  Vorlage:  "+v, "  Template: "+v)
	}
	if v, _ := res["password"].(string); v != "" {
		c.say("  Passwort: "+v, "  Password: "+v)
	}
}

// exitCodeFor ordnet einen Fehler des Ablaufs einem Exit-Code zu.
func exitCodeFor(j *jobError) int {
	switch j.kind {
	case "INPUT":
		return exitInput
	case "PACK", "DISKSPACE":
		return exitPack
	case "PAR2":
		return exitPar2
	case "NZB":
		return exitOutput
	case "UPLOAD":
		if nntp.IsFatal(j.err) {
			return exitLogin
		}
		return exitUpload
	}
	return exitError
}

func (c *cli) testConnection(cfg config.AppConfig) int {
	c.say("Teste Verbindung zu "+cfg.Host+" ...", "Testing connection to "+cfg.Host+" ...")
	res := testConn(cfg.ServerConfig)
	if !res.Success {
		c.sayErr("Verbindungstest FEHLGESCHLAGEN: "+res.Error, "Connection test FAILED: "+toEN(res.Error))
		return exitLogin
	}
	c.say(fmt.Sprintf("Verbindungstest OK: %s (%d ms)", res.ConnNote, res.LatencyMs),
		fmt.Sprintf("Connection test OK: %s (%d ms)", toEN(res.ConnNote), res.LatencyMs))
	return exitOK
}

// testConn ist in Tests austauschbar (kein echter Server nötig).
var testConn = nntp.TestConnection

// --- Einstellungen (--config) ----------------------------------------------

var errAbort = errors.New("input aborted")

// readLine liest eine Zeile; false bei Dateiende oder Strg+Z/Strg+D.
func (c *cli) readLine() (string, bool) {
	line, err := c.in.ReadString('\n')
	if err != nil && line == "" {
		return "", false
	}
	return strings.TrimSpace(line), true
}

// readSecret liest ohne Anzeige (wenn ein Terminal da ist). Strg+C stellt die Anzeige wieder her.
func (c *cli) readSecret(prompt string) (string, bool) {
	c.mu.Lock()
	fmt.Fprint(c.out, prompt)
	c.mu.Unlock()
	if c.inFile != nil {
		if restore, ok := echoOff(c.inFile); ok {
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
			done := make(chan struct{})
			go func() {
				select {
				case <-sigs:
					restore()
					fmt.Fprintln(c.out)
					os.Exit(exitInterrupts)
				case <-done:
				}
			}()
			line, ok := c.readLine()
			close(done)
			signal.Stop(sigs)
			restore()
			fmt.Fprintln(c.out)
			return line, ok
		}
	}
	return c.readLine()
}

// ask fragt so lange, bis check die Eingabe annimmt. Enter übernimmt den aktuellen Wert.
func (c *cli) ask(labelDE, labelEN, hint, cur string, check func(string) (string, string, string)) (string, error) {
	for {
		prompt := c.t(labelDE, labelEN)
		if hint != "" {
			prompt += " (" + hint + ")"
		}
		c.mu.Lock()
		fmt.Fprintf(c.out, "%s [%s]: ", prompt, cur)
		c.mu.Unlock()
		in, ok := c.readLine()
		if !ok {
			return "", errAbort
		}
		if in == "" {
			in = cur
		}
		v, errDE, errEN := check(in)
		if errDE == "" {
			return v, nil
		}
		c.say("  "+errDE, "  "+errEN)
	}
}

func (c *cli) askInt(labelDE, labelEN string, cur, lo, hi int) (int, error) {
	hint := fmt.Sprintf("%d-%d", lo, hi)
	v, err := c.ask(labelDE, labelEN, hint, strconv.Itoa(cur), func(s string) (string, string, string) {
		n, err := strconv.Atoi(s)
		if err != nil || n < lo || n > hi {
			return "", fmt.Sprintf("Bitte eine Zahl von %d bis %d eingeben.", lo, hi), fmt.Sprintf("Please enter a number from %d to %d.", lo, hi)
		}
		return s, "", ""
	})
	if err != nil {
		return 0, err
	}
	n, _ := strconv.Atoi(v)
	return n, nil
}

func (c *cli) askBool(labelDE, labelEN string, cur bool) (bool, error) {
	yes, no := c.t("j", "y"), "n"
	show := no
	if cur {
		show = yes
	}
	v, err := c.ask(labelDE, labelEN, yes+"/"+no, show, func(s string) (string, string, string) {
		switch strings.ToLower(s) {
		case "j", "ja", "y", "yes":
			return "1", "", ""
		case "n", "nein", "no":
			return "0", "", ""
		}
		return "", "Bitte j (ja) oder n (nein) eingeben.", "Please enter y (yes) or n (no)."
	})
	return v == "1", err
}

func (c *cli) askChoice(labelDE, labelEN string, choices []string, cur string) (string, error) {
	return c.ask(labelDE, labelEN, strings.Join(choices, "/"), cur, func(s string) (string, string, string) {
		for _, ch := range choices {
			if strings.EqualFold(s, ch) {
				return ch, "", ""
			}
		}
		list := strings.Join(choices, ", ")
		return "", "Erlaubt: " + list, "Allowed: " + list
	})
}

// askText: freier Text; "-" leert das Feld (wenn erlaubt).
func (c *cli) askText(labelDE, labelEN, hintDE, hintEN, cur string, required bool, extra func(string) (string, string)) (string, error) {
	return c.ask(labelDE, labelEN, c.t(hintDE, hintEN), cur, func(s string) (string, string, string) {
		if (s == "-" || strings.TrimSpace(s) == "") && !required {
			return "", "", ""
		}
		if strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return "", "Steuerzeichen sind nicht erlaubt.", "Control characters are not allowed."
		}
		if required && strings.TrimSpace(s) == "" {
			return "", "Dieses Feld darf nicht leer sein.", "This field must not be empty."
		}
		if extra != nil {
			if de, en := extra(s); de != "" {
				return "", de, en
			}
		}
		return s, "", ""
	})
}

// askSecret: Enter behält, "-" löscht, sonst neuer Wert (verdeckt).
func (c *cli) askSecret(labelDE, labelEN string, cur string, check func(string) error) (string, error) {
	state := c.t("leer", "empty")
	if cur != "" {
		state = c.t("gespeichert", "saved")
	}
	for {
		v, ok := c.readSecret(fmt.Sprintf("%s (%s) [%s]: ", c.t(labelDE, labelEN),
			c.t("Eingabe unsichtbar, Enter = behalten, - = löschen", "hidden input, Enter = keep, - = clear"), state))
		if !ok {
			return "", errAbort
		}
		switch v {
		case "":
			return cur, nil
		case "-":
			return "", nil
		}
		if check != nil {
			if err := check(v); err != nil {
				c.say("  "+err.Error(), "  "+toEN(err.Error()))
				continue
			}
		}
		return v, nil
	}
}

// configure fragt alle Einstellungen der Reihe nach ab und speichert sie in config.json.
func (c *cli) configure(cfg config.AppConfig) int {
	if guiRunning() {
		c.say("Hinweis: Die Weboberfläche ist geöffnet. Speichert sie danach, überschreibt sie diese Einstellungen.",
			"Note: The web interface is open. If it saves afterwards, it overwrites these settings.")
	}
	err := c.askAll(&cfg)
	if errors.Is(err, errAbort) {
		c.say("\nAbgebrochen, nichts gespeichert.", "\nCancelled, nothing saved.")
		return exitInterrupts
	}
	cfg.JobSettings.Sanitize()
	config.SanitizeServer(&cfg.ServerConfig)

	c.printSummary(cfg)
	save, err := c.askBool("Speichern?", "Save?", true)
	if err != nil || !save {
		c.say("Nichts gespeichert.", "Nothing saved.")
		return exitOK
	}
	if err := c.a.saveConfig(cfg); err != nil {
		c.sayErr("Speichern fehlgeschlagen: "+err.Error(), "Saving failed: "+err.Error())
		return exitError
	}
	c.say("Gespeichert: "+c.a.configPath, "Saved: "+c.a.configPath)
	if test, err := c.askBool("Verbindung jetzt testen?", "Test the connection now?", true); err == nil && test {
		return c.testConnection(cfg)
	}
	return exitOK
}

func (c *cli) section(de, en string) { c.say("── "+de+" ──", "── "+en+" ──") }

func (c *cli) askAll(cfg *config.AppConfig) error {
	var err error
	lang := cfg.Language
	if lang != "en" {
		lang = "de"
	}
	if cfg.Language, err = c.askChoice("Sprache / Language", "Sprache / Language", []string{"de", "en"}, lang); err != nil {
		return err
	}
	c.lang = cfg.Language

	c.section("Newsserver", "News server")
	if cfg.Host, err = c.askText("NNTP-Host", "NNTP host", "z. B. news.anbieter.de", "e.g. news.provider.com", cfg.Host, true,
		func(s string) (string, string) {
			if strings.ContainsAny(s, " /\\") {
				return "Nur der Servername, ohne Leerzeichen oder Schrägstriche.", "Server name only, no spaces or slashes."
			}
			return "", ""
		}); err != nil {
		return err
	}
	if cfg.Port, err = c.askInt("Port (563/443 = SSL, 119 = ohne)", "Port (563/443 = SSL, 119 = plain)", max(cfg.Port, 1), 1, 65535); err != nil {
		return err
	}
	if cfg.Connections, err = c.askInt("Verbindungen", "Connections", max(cfg.Connections, 1), 1, nntp.MaxConnections); err != nil {
		return err
	}
	if cfg.Username, err = c.askText("Benutzername", "Username", "- = leeren", "- = clear", cfg.Username, false, nil); err != nil {
		return err
	}
	if cfg.Password, err = c.askSecret("Passwort", "Password", cfg.Password, nil); err != nil {
		return err
	}
	if cfg.Newsgroup, err = c.askText("Newsgroups", "Newsgroups", "mehrere mit , trennen", "separate several with ,", cfg.Newsgroup, true, nil); err != nil {
		return err
	}
	if cfg.RandomizePoster, err = c.askBool("Zufälliger From-Header", "Random From header", cfg.RandomizePoster); err != nil {
		return err
	}
	if !cfg.RandomizePoster {
		if cfg.Poster, err = c.askText("From-Header", "From header", "Name <mail@example.invalid>", "Name <mail@example.invalid>", cfg.Poster, true, nil); err != nil {
			return err
		}
	}
	verify, err := c.askBool("Nach dem Upload prüfen, ob alle Teile angekommen sind", "Check after upload that all parts arrived", !cfg.SkipVerify)
	if err != nil {
		return err
	}
	cfg.SkipVerify = !verify

	c.section("Packen & Upload", "Packing & upload")
	mode := "1"
	if cfg.Direct() {
		mode = "2"
	}
	if mode, err = c.ask("Standard-Modus (1 = Packen und hochladen, 2 = Nur hochladen)", "Default mode (1 = pack and upload, 2 = upload only)", "1/2", mode,
		func(s string) (string, string, string) {
			if s == "1" || s == "2" {
				return s, "", ""
			}
			return "", "Bitte 1 oder 2 eingeben.", "Please enter 1 or 2."
		}); err != nil {
		return err
	}
	cfg.UploadMode = config.UploadModePack
	if mode == "2" {
		cfg.UploadMode = config.UploadModeDirect
	}

	if !cfg.Direct() {
		if err = c.askEngine(cfg); err != nil {
			return err
		}
		if cfg.PartSizeMB, err = c.askInt("Part-Größe in MB", "Part size in MB", cfg.PartSizeMB, 1, 10000); err != nil {
			return err
		}
	} else {
		par2On, err := c.askBool("PAR2-Wiederherstellungsdateien erstellen", "Create PAR2 recovery files", !cfg.Par2Disabled)
		if err != nil {
			return err
		}
		cfg.Par2Disabled = !par2On
	}
	if !cfg.Direct() || !cfg.Par2Disabled {
		if err = c.askPar2Engine(cfg); err != nil {
			return err
		}
		if cfg.Par2Pct, err = c.askInt("PAR2-Redundanz in %", "PAR2 redundancy in %", cfg.Par2Pct, 0, 100); err != nil {
			return err
		}
	}
	if !cfg.Direct() {
		if cfg.AutoPassword, err = c.askBool("Zufälliges Archiv-Passwort", "Random archive password", cfg.AutoPassword); err != nil {
			return err
		}
		if cfg.AutoPassword {
			if cfg.PasswordLength, err = c.askInt("Passwort-Länge", "Password length", cfg.PasswordLength, 8, 128); err != nil {
				return err
			}
		} else if cfg.ArchivePassword, err = c.askSecret("Eigenes Archiv-Passwort (leer = unverschlüsselt)", "Own archive password (empty = unencrypted)",
			cfg.ArchivePassword, func(s string) error { return checkPassword(s, "manuelle") }); err != nil {
			return err
		}
	}
	if cfg.Obfuscate, err = c.askBool("Dateinamen & Header verschleiern", "Obfuscate filenames & headers", cfg.Obfuscate); err != nil {
		return err
	}
	if cfg.Obfuscate {
		if cfg.ObfuscationLength, err = c.askInt("Länge Tarnname", "Random name length", cfg.ObfuscationLength, 8, 128); err != nil {
			return err
		}
	}

	c.section("Ausgabe", "Output")
	withTpl, err := c.askBool("Posting-Vorlage (.txt) erstellen", "Create posting template (.txt)", !cfg.NoPostingTemplate)
	if err != nil {
		return err
	}
	cfg.NoPostingTemplate = !withTpl
	if withTpl {
		if cfg.TemplateType, err = c.askChoice("Vorlage", "Template", []string{"movies_series", "games", "misc"}, cfg.TemplateType); err != nil {
			return err
		}
		if cfg.TemplateType == "movies_series" {
			if cfg.OnlineMetadata, err = c.askBool("Cover & Beschreibung online suchen, Cover über Bildhoster UYL (TMDB, TVMaze, DuckDuckGo, UYL)",
				"Search cover & description online, cover via image host UYL (TMDB, TVMaze, DuckDuckGo, UYL)", cfg.OnlineMetadata); err != nil {
				return err
			}
		}
	}
	cfg.NzbOutDir, err = c.askText("Ausgabeordner für NZB/TXT", "Output folder for NZB/TXT",
		"leer bzw. - = neben der Quelle", "empty or - = next to the source", cfg.NzbOutDir, false,
		func(s string) (string, string) {
			if info, err := os.Stat(s); err != nil || !info.IsDir() {
				return "Ordner nicht gefunden.", "Folder not found."
			}
			return "", ""
		})
	return err
}

// Erkennung der installierten Programme (in Tests austauschbar, damit sie nicht vom Rechner abhängen).
var (
	detectEngines     = archiver.DetectEngines
	detectPar2Engines = par2.DetectPar2Engines
)

// Kurznamen für die Eingabe (intern heißen die Engines anders).
var (
	engineLabels = map[archiver.EngineType]string{archiver.EngineRAR: "rar", archiver.Engine7Zip: "7z", archiver.EngineNative: "split"}
	par2Labels   = map[par2.Par2EngineType]string{par2.EngineParPar: "parpar", par2.EngineTurbo: "par2"}
)

func (c *cli) askEngine(cfg *config.AppConfig) error {
	labels := engineLabels
	var found []string
	ids := map[string]archiver.EngineType{}
	for _, e := range detectEngines() {
		if l, ok := labels[e.ID]; ok {
			found = append(found, l)
			ids[l] = e.ID
		}
	}
	cur := labels[cfg.Engine]
	if _, ok := ids[cur]; !ok && len(found) > 0 {
		cur = found[0]
	}
	v, err := c.askChoice("Archiv-Engine (auf diesem Rechner gefunden)", "Archive engine (found on this computer)", found, cur)
	if err == nil {
		cfg.Engine = ids[v]
	}
	return err
}

func (c *cli) askPar2Engine(cfg *config.AppConfig) error {
	labels := par2Labels
	var found []string
	ids := map[string]par2.Par2EngineType{}
	for _, e := range detectPar2Engines() {
		if l, ok := labels[e.ID]; ok && e.Path != "" {
			found = append(found, l)
			ids[l] = e.ID
		}
	}
	if len(found) == 0 {
		c.say("  Keine PAR2-Engine gefunden (parpar oder par2 in den Programmordner legen oder installieren).",
			"  No PAR2 engine found (place parpar or par2 in the program folder or install it).")
		return nil
	}
	cur := labels[cfg.Par2Engine]
	if _, ok := ids[cur]; !ok {
		cur = found[0]
	}
	v, err := c.askChoice("PAR2-Engine (auf diesem Rechner gefunden)", "PAR2 engine (found on this computer)", found, cur)
	if err == nil {
		cfg.Par2Engine = ids[v]
	}
	return err
}

func (c *cli) printSummary(cfg config.AppConfig) {
	yn := func(b bool) string {
		if b {
			return c.t("ja", "yes")
		}
		return c.t("nein", "no")
	}
	hidden := func(s string) string {
		if s == "" {
			return c.t("(leer)", "(empty)")
		}
		return "********"
	}
	mode := c.t("Packen und hochladen", "Pack and upload")
	if cfg.Direct() {
		mode = c.t("Nur hochladen", "Upload only")
	}
	outDir := cfg.NzbOutDir
	if outDir == "" {
		outDir = c.t("neben der Quelle", "next to the source")
	}
	c.say("\n── Zusammenfassung ──", "\n── Summary ──")
	rows := [][3]string{
		{"Sprache", "Language", cfg.Language},
		{"Server", "Server", fmt.Sprintf("%s:%d, %d %s", cfg.Host, cfg.Port, cfg.Connections, c.t("Verbindungen", "connections"))},
		{"Benutzer", "User", cfg.Username},
		{"Passwort", "Password", hidden(cfg.Password)},
		{"Newsgroups", "Newsgroups", cfg.Newsgroup},
		{"Zufälliger From-Header", "Random From header", yn(cfg.RandomizePoster)},
		{"Prüfung nach Upload", "Check after upload", yn(!cfg.SkipVerify)},
		{"Modus", "Mode", mode},
		{"Archiv / Part", "Archive / part", fmt.Sprintf("%s, %d MB", engineLabels[cfg.Engine], cfg.PartSizeMB)},
		{"PAR2", "PAR2", fmt.Sprintf("%s, %d %%", par2Labels[cfg.Par2Engine], cfg.EffectivePar2Pct())},
		{"Zufälliges Passwort", "Random password", yn(cfg.AutoPassword)},
		{"Verschleiern", "Obfuscate", yn(cfg.Obfuscate)},
		{"Posting-Vorlage", "Posting template", yn(!cfg.NoPostingTemplate) + " (" + cfg.TemplateType + ")"},
		{"Online-Infos + Cover (UYL)", "Online info + cover (UYL)", yn(cfg.OnlineMetadata)},
		{"Ausgabeordner", "Output folder", outDir},
	}
	for _, r := range rows {
		c.say(fmt.Sprintf("  %-24s %s", r[0]+":", r[2]), fmt.Sprintf("  %-24s %s", r[1]+":", r[2]))
	}
}

// guiRunning: ist die Weboberfläche auf diesem Rechner gerade offen?
func guiRunning() bool {
	cl := &http.Client{Timeout: 400 * time.Millisecond}
	resp, err := cl.Get("http://" + listenAddr + "/api/system-info")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

func helpText(lang string) string {
	if lang == "en" {
		return `Usenet GoUp ` + version + ` (command line)

Usage:
  usenet-goup --config              set up and save settings (asks one by one)
  usenet-goup PATH                  upload a file or folder with the saved settings
  usenet-goup --direct PATH         this time "upload only" (files unchanged)
  usenet-goup --pack PATH           this time "pack and upload"
  usenet-goup --dry-run PATH        only pack and create PAR2, no upload
  usenet-goup --test                test the connection to the news server
  usenet-goup --help | --version

Options for an upload:
  --ask-password    with --direct: ask (hidden) for the password of your own archive
  --no-template     create only the NZB, no posting template
  --out FOLDER      write NZB/TXT into this folder
  --nfo FILE        use this NFO file
  --lang de|en      language of the output

Exit codes:
  0 success            1 unexpected error      2 wrong call
  3 uploaded, but the check reports missing parts (NZB was written)
  4 no/invalid settings (run --config)          5 problem with the source
  6 packing failed      7 PAR2 failed           8 login/connection refused
  9 upload failed after all retries            10 NZB/template not writable
  130 cancelled with Ctrl+C`
	}
	return `Usenet GoUp ` + version + ` (Kommandozeile)

Aufruf:
  usenet-goup --config              Einstellungen abfragen und speichern
  usenet-goup PFAD                  Datei oder Ordner mit den gespeicherten Einstellungen hochladen
  usenet-goup --direct PFAD         diesmal "Nur hochladen" (Dateien unverändert)
  usenet-goup --pack PFAD           diesmal "Packen und hochladen"
  usenet-goup --dry-run PFAD        nur packen und PAR2 erstellen, nicht hochladen
  usenet-goup --test                Verbindung zum Newsserver testen
  usenet-goup --help | --version

Optionen beim Hochladen:
  --ask-password    mit --direct: Passwort des eigenen Archivs verdeckt abfragen
  --no-template     nur NZB erstellen, keine Posting-Vorlage
  --out ORDNER      NZB/TXT in diesen Ordner schreiben
  --nfo DATEI       diese NFO-Datei verwenden
  --lang de|en      Sprache der Ausgabe

Exit-Codes:
  0 Erfolg             1 unerwarteter Fehler   2 falscher Aufruf
  3 hochgeladen, aber die Prüfung meldet fehlende Teile (NZB wurde geschrieben)
  4 keine/ungültige Einstellungen (--config ausführen)   5 Problem mit der Quelle
  6 Packen fehlgeschlagen   7 PAR2 fehlgeschlagen   8 Login/Verbindung abgelehnt
  9 Upload nach allen Wiederholungen fehlgeschlagen   10 NZB/Vorlage nicht schreibbar
  130 mit Strg+C abgebrochen`
}
