package media

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"usenet-goup/internal/sysproc"
)

// Bildhoster UYL (beta.uyl.me, "Mihalism Multi Host"). Er wird vom Board empfohlen, weil dort
// Direktlinks auf TMDB & Co. gesperrt sind. Gast-Upload ohne Konto und ohne Schlüssel.
// Wird nur mit dem Haken "Cover & Beschreibung online suchen" genutzt.
const (
	uylImgPrefix   = "https://beta.uyl.me/lab/img.php?image="
	uylResize800   = "5" // Formularwert für "800x600 (15-inch monitor)"
	uylMaxFileSize = 6 << 20
	uylMaxResponse = 1 << 20
)

// uylBase ist in Tests austauschbar (Testserver statt echtem Hoster).
var uylBase = "https://beta.uyl.me/lab/"

// Nur ein Bildname aus Buchstaben, Ziffern, _ . - wird übernommen: Die Antwortseite kann so
// nichts Fremdes (BB-Code, Skript, andere Adresse) in die Posting-Vorlage einschleusen.
var uylImgRe = regexp.MustCompile(`https://beta\.uyl\.me/lab/img\.php\?image=([A-Za-z0-9_][A-Za-z0-9_.\-]{0,150}\.(?:jpe?g|png|gif))`)

// Sitzungskennung der Upload-Seite (im Skript und im versteckten Formularfeld).
var uylSessionRe = regexp.MustCompile(`name="session" value="([0-9a-f]{16,80})"|session\s*:\s*'([0-9a-f]{16,80})'`)

var uylImageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true}

// UploadCoverToUYL lädt ein Cover zu UYL hoch (auf 800x600 verkleinert) und liefert den
// Direktlink für [IMG]...[/IMG]. Quelle ist eine https-Adresse (Poster von TMDB/TVMaze, UYL
// holt es selbst ab) oder eine lokale Bilddatei aus dem Quellordner.
func UploadCoverToUYL(client *http.Client, source string) (string, error) {
	// Eigene Cookie-Ablage je Upload: UYL ordnet die Datei über die PHP-Sitzung zu.
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Transport: client.Transport, Timeout: client.Timeout, Jar: jar}
	if strings.HasPrefix(strings.ToLower(source), "https://") {
		return uylFromURL(c, source)
	}
	return uylFromFile(c, source)
}

// URL-Upload: ein Formular, UYL lädt das Bild selbst von TMDB/TVMaze.
func uylFromURL(c *http.Client, source string) (string, error) {
	u, err := url.Parse(source)
	if err != nil || u.Host == "" || strings.ContainsAny(source, " \r\n\"'<>") {
		return "", errors.New("Cover-Adresse ungültig")
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("userfile[]", source)
	_ = mw.WriteField("upload_type", "url-standard")
	_ = mw.WriteField("image_resize", uylResize800)
	_ = mw.Close()
	return uylSubmit(c, "upload.php", mw.FormDataContentType(), &body)
}

// Datei-Upload wie im Browser: 1. Upload-Seite holen (Sitzung), 2. Datei an ulfy.php,
// 3. Formular an upload.php abschicken, das die Ergebnisseite mit den Links liefert.
func uylFromFile(c *http.Client, path string) (string, error) {
	data, name, err := readLocalCover(path)
	if err != nil {
		return "", err
	}
	page, err := uylGet(c, "index.php")
	if err != nil {
		return "", err
	}
	m := uylSessionRe.FindSubmatch(page)
	if m == nil {
		return "", errors.New("UYL-Upload-Seite unbekannt (Seite geändert)")
	}
	session := string(m[1]) + string(m[2])

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("name", name)
	_ = mw.WriteField("chunk", "0")
	_ = mw.WriteField("chunks", "1")
	_ = mw.WriteField("session", session)
	_ = mw.WriteField("upload_type", "ulfy_normal")
	part, err := mw.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	_, _ = part.Write(data)
	_ = mw.Close()
	if _, err := uylPost(c, "ulfy.php", mw.FormDataContentType(), &body); err != nil {
		return "", err
	}

	form := url.Values{"session": {session}, "upload_type": {"ulfy_standard"}, "image_resize": {uylResize800}}
	return uylSubmit(c, "upload.php", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
}

// uylSubmit schickt das Formular ab und liest den Bildlink aus der Ergebnisseite.
func uylSubmit(c *http.Client, path, contentType string, body io.Reader) (string, error) {
	page, err := uylPost(c, path, contentType, body)
	if err != nil {
		return "", err
	}
	if m := uylImgRe.FindSubmatch(page); m != nil {
		return uylImgPrefix + string(m[1]), nil
	}
	return "", errors.New("UYL hat keinen Bildlink geliefert (Bild abgelehnt, Sicherheitscode verlangt oder Seite geändert)")
}

func uylGet(c *http.Client, path string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, uylBase+path, nil)
	if err != nil {
		return nil, err
	}
	return uylDo(c, req)
}

func uylPost(c *http.Client, path, contentType string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, uylBase+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return uylDo(c, req)
}

func uylDo(c *http.Client, req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Usenet-GoUp)")
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("UYL nicht erreichbar: %v", err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(io.LimitReader(resp.Body, uylMaxResponse))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("UYL antwortet mit HTTP %d", resp.StatusCode)
	}
	return page, nil
}

// readLocalCover prüft Größe, Endung und Inhalt (echtes Bild), bevor etwas den Rechner verlässt.
func readLocalCover(path string) ([]byte, string, error) {
	norm := sysproc.NormalizePath(path)
	info, err := sysproc.CheckPlainPath(norm)
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", errors.New("Cover-Datei nicht lesbar")
	}
	if info.Size() > uylMaxFileSize {
		return nil, "", errors.New("Cover-Datei zu groß (höchstens 6 MB)")
	}
	ext := strings.ToLower(filepath.Ext(norm))
	if !uylImageExts[ext] {
		return nil, "", errors.New("Cover muss JPG, PNG oder GIF sein")
	}
	data, err := os.ReadFile(norm)
	if err != nil {
		return nil, "", errors.New("Cover-Datei nicht lesbar")
	}
	if !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return nil, "", errors.New("Cover-Datei ist kein Bild")
	}
	return data, "cover" + ext, nil // neutraler Name: der Ordnername verlässt den Rechner nicht
}

// localImages liefert die Bilddateien (JPG, PNG, GIF) im Ordner der Quelle.
func localImages(sourcePath string) []string {
	normSrc := sysproc.NormalizePath(sourcePath)
	info, err := os.Stat(normSrc)
	if err != nil {
		return nil
	}
	dir := normSrc
	if !info.IsDir() {
		dir = filepath.Dir(normSrc)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && uylImageExts[strings.ToLower(filepath.Ext(e.Name()))] {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// FindNamedLocalCover: eindeutig benannte Cover (cover, poster, folder, front) im Quellordner.
// Sie haben Vorrang vor dem Poster aus der Online-Suche.
func FindNamedLocalCover(sourcePath string) string {
	imgs := localImages(sourcePath)
	for _, pref := range []string{"cover", "poster", "folder", "front"} {
		for _, p := range imgs {
			base := filepath.Base(p)
			if strings.EqualFold(strings.TrimSuffix(base, filepath.Ext(base)), pref) {
				return p
			}
		}
	}
	return ""
}

// FindSoleLocalImage: genau ein Bild im Ordner, egal wie es heißt. Bei mehreren Bildern
// (z. B. Screenshots) wird nicht geraten.
func FindSoleLocalImage(sourcePath string) string {
	if imgs := localImages(sourcePath); len(imgs) == 1 {
		return imgs[0]
	}
	return ""
}

// IsUYLLink: stammt der Link von UYL?
func IsUYLLink(s string) bool {
	return strings.HasPrefix(s, uylImgPrefix) && uylImgRe.MatchString(s)
}
