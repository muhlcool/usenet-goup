package sysproc

import (
	"os"
	"path/filepath"
)

// dialogTitle: Fenstertitel des Dateidialogs in der Sprache der Oberfläche.
func dialogTitle(mode string, en bool) string {
	switch {
	case mode == "folder" || mode == "nzbdir":
		return pick(en, "Select folder", "Ordner auswählen")
	case mode == "nfo":
		return pick(en, "Select NFO file", "NFO-Datei auswählen")
	default:
		return pick(en, "Select file", "Datei auswählen")
	}
}

func allFilesLabel(en bool) string { return pick(en, "All files", "Alle Dateien") }

func pick(en bool, enText, deText string) string {
	if en {
		return enText
	}
	return deText
}

// StartDir: Ordner, in dem der Dateidialog startet. Ausgehend vom zuletzt benutzten Ordner
// geht es so lange eine Ebene höher, bis ein vorhandener Ordner gefunden ist
// (z. B. gelöschter Unterordner, abgezogener USB-Stick); sonst der Fallback (Programmordner).
func StartDir(last, fallback string) string {
	if last == "" || IsDeviceNamespace(last) {
		return fallback
	}
	p := filepath.Clean(last)
	for {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return fallback
		}
		p = parent
	}
}
