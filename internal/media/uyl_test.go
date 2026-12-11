package media

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Ausschnitt der echten Ergebnisseite von beta.uyl.me (upload.php).
const uylResultPage = `<td><input readonly="readonly" class="input_field" type="text" value="https://beta.uyl.me/lab/viewer.php?file=4311_a3o7wagutu6yw4fjbkywrmowhst_inxl.jpg" /></td><td>Imagelink</td>
<td><input readonly="readonly" class="input_field" type="text" value="https://beta.uyl.me/lab/img.php?image=4311_a3o7wagutu6yw4fjbkywrmowhst_inxl.jpg" /></td><td>Direct Link</td>
<td><input value="[URL=https://beta.uyl.me/lab/][IMG]https://beta.uyl.me/lab/img.php?image=4311_a3o7wagutu6yw4fjbkywrmowhst_inxl.jpg[/IMG][/URL]" /></td><td>Hotlink for Forum</td>`

// Ausschnitt der echten Upload-Seite (index.php) mit Sitzungskennung.
const uylIndexPage = `multipart_params: {session : '12632849246eb2843f99285785c3103a372e3c8a402387425670', upload_type : 'ulfy_normal'},
<input type="hidden" name="session" value="12632849246eb2843f99285785c3103a372e3c8a402387425670" />`

const testSession = "12632849246eb2843f99285785c3103a372e3c8a402387425670"

// fakeUYL bildet die drei Seiten nach. Die Ergebnisseite gibt es nur, wenn vorher die Datei
// mit derselben Sitzung (Cookie + session-Feld) angekommen ist, wie beim echten Hoster.
type fakeUYL struct {
	t        *testing.T
	result   string
	urlForm  map[string]string
	fileForm map[string]string
	file     []byte
	gotFile  bool
}

func (f *fakeUYL) client() *http.Client {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lab/index.php":
			http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: "abc"})
			_, _ = io.WriteString(w, uylIndexPage)
		case "/lab/ulfy.php":
			if c, err := r.Cookie("PHPSESSID"); err != nil || c.Value != "abc" {
				f.t.Error("ulfy.php ohne Sitzungs-Cookie")
			}
			_ = r.ParseMultipartForm(8 << 20)
			f.fileForm = map[string]string{}
			for k, v := range r.MultipartForm.Value {
				f.fileForm[k] = v[0]
			}
			if fh := r.MultipartForm.File["file"]; len(fh) == 1 {
				fl, _ := fh[0].Open()
				f.file, _ = io.ReadAll(fl)
				f.fileForm["filename"] = fh[0].Filename
				f.gotFile = f.fileForm["session"] == testSession
			}
			_, _ = io.WriteString(w, `{"jsonrpc" : "2.0", "result" : null, "id" : "id"}`)
		case "/lab/upload.php":
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "multipart/") {
				_ = r.ParseMultipartForm(8 << 20)
				f.urlForm = map[string]string{}
				for k, v := range r.MultipartForm.Value {
					f.urlForm[k] = v[0]
				}
				_, _ = io.WriteString(w, f.result)
				return
			}
			_ = r.ParseForm()
			if r.PostForm.Get("session") != testSession || r.PostForm.Get("upload_type") != "ulfy_standard" ||
				r.PostForm.Get("image_resize") != "5" || !f.gotFile {
				_, _ = io.WriteString(w, `<span>Security Code:</span> Bitte Datei auswählen`)
				return
			}
			_, _ = io.WriteString(w, f.result)
		default:
			f.t.Errorf("unerwartete Anfrage: %s %s", r.Method, r.URL.Path)
		}
	}))
	f.t.Cleanup(srv.Close)
	old := uylBase
	uylBase = srv.URL + "/lab/"
	f.t.Cleanup(func() { uylBase = old })
	return srv.Client()
}

func TestUYLURLUpload(t *testing.T) {
	f := &fakeUYL{t: t, result: uylResultPage}
	link, err := UploadCoverToUYL(f.client(), "https://image.tmdb.org/t/p/w500/a3o7wAGUTu6Yw4fJbKYwrMOwHST.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if link != "https://beta.uyl.me/lab/img.php?image=4311_a3o7wagutu6yw4fjbkywrmowhst_inxl.jpg" {
		t.Fatalf("falscher Link: %s", link)
	}
	if f.urlForm["upload_type"] != "url-standard" || f.urlForm["image_resize"] != "5" ||
		f.urlForm["userfile[]"] != "https://image.tmdb.org/t/p/w500/a3o7wAGUTu6Yw4fJbKYwrMOwHST.jpg" {
		t.Fatalf("Formular falsch: %v", f.urlForm)
	}
	if _, ok := f.urlForm["recaptcha_response_field"]; ok {
		t.Fatal("es darf nichts zum Sicherheitscode gesendet werden")
	}
}

func TestUYLFileUploadLikeBrowser(t *testing.T) {
	f := &fakeUYL{t: t, result: uylResultPage}
	dir := t.TempDir()
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00")
	img := filepath.Join(dir, "Peppa Staffel 1 Poster-final.PNG")
	_ = os.WriteFile(img, png, 0o600)
	link, err := UploadCoverToUYL(f.client(), img)
	if err != nil {
		t.Fatal(err)
	}
	if !IsUYLLink(link) {
		t.Fatalf("Link: %s", link)
	}
	if f.fileForm["upload_type"] != "ulfy_normal" || f.fileForm["name"] != "cover.png" || f.fileForm["filename"] != "cover.png" ||
		f.fileForm["chunks"] != "1" || string(f.file) != string(png) {
		t.Fatalf("Datei-Upload falsch (Name muss neutral sein): %v", f.fileForm)
	}
}

func TestLocalCoverChoice(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mkv")
	_ = os.WriteFile(src, []byte("x"), 0o600)
	if FindNamedLocalCover(src) != "" || FindSoleLocalImage(src) != "" {
		t.Fatal("ohne Bild darf nichts gefunden werden")
	}
	one := filepath.Join(dir, "irgendwas.jpg")
	_ = os.WriteFile(one, []byte("\xff\xd8\xff"), 0o600)
	if FindNamedLocalCover(src) != "" || FindSoleLocalImage(src) != one {
		t.Fatal("ein einzelnes Bild mit beliebigem Namen muss gefunden werden")
	}
	_ = os.WriteFile(filepath.Join(dir, "screen2.jpg"), []byte("\xff\xd8\xff"), 0o600)
	if FindSoleLocalImage(src) != "" {
		t.Fatal("bei mehreren Bildern darf nicht geraten werden")
	}
	named := filepath.Join(dir, "Folder.JPEG")
	_ = os.WriteFile(named, []byte("\xff\xd8\xff"), 0o600)
	if FindNamedLocalCover(src) != named {
		t.Fatal("folder.jpeg muss als Cover erkannt werden")
	}
}

func TestUYLRejectsBadInputAndAnswers(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "cover.jpg")
	_ = os.WriteFile(fake, []byte("kein Bild, sondern Text"), 0o600)
	f := &fakeUYL{t: t, result: uylResultPage}
	client := f.client()
	if _, err := UploadCoverToUYL(client, fake); err == nil {
		t.Fatal("Text als Bild akzeptiert")
	}
	if _, err := UploadCoverToUYL(client, "https://x.example/a b.jpg"); err == nil {
		t.Fatal("ungültige Adresse akzeptiert")
	}
	// Präparierte Antwort: nur ein sauberer Bildname wird übernommen.
	f2 := &fakeUYL{t: t, result: `https://beta.uyl.me/lab/img.php?image=../../evil.php https://beta.uyl.me/lab/img.php?image=ok_1.jpg[/IMG][URL=https://evil.example]`}
	link, err := UploadCoverToUYL(f2.client(), "https://image.tmdb.org/t/p/w500/x.jpg")
	if err != nil || link != "https://beta.uyl.me/lab/img.php?image=ok_1.jpg" {
		t.Fatalf("Link nicht sauber: %q %v", link, err)
	}
	f3 := &fakeUYL{t: t, result: `<span>Security Code:</span>`}
	if _, err := UploadCoverToUYL(f3.client(), "https://image.tmdb.org/t/p/w500/x.jpg"); err == nil {
		t.Fatal("fehlender Link nicht erkannt")
	}
}
