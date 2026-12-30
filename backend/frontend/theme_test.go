package frontend

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestThemeVariables(t *testing.T) {
	html := read(t, "static/index.html")
	for _, want := range []string{
		"prefers-color-scheme: dark", "color-scheme: light dark",
		"--bg: #F7FAFC", "--bg: #12203A", "--surface: #FFFFFF", "--surface: #1A2B4A",
		"--hover: #E8F1F7", "--hover: #22365A", "--border: #CFE3EF", "--border: #2C4066",
		"--border-strong: #6F8299", "--border-strong: #6C84A8", "--text: #12203A", "--text: #F7FAFC",
		"--muted: #4A5B75", "--muted: #A9BBD3", "--accent: #7A5C0C", "--accent: #C9A227",
		"--danger: #B3261E", "--danger: #FF9C94", "--success: #1F6B45", "--success: #7FD1A6",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html lacks %q", want)
		}
	}
}

func TestNoHardCodedColours(t *testing.T) {
	colour := regexp.MustCompile(`#[0-9a-fA-F]{6}\b|#[0-9a-fA-F]{3}\b|rgba?\(`)
	err := filepath.WalkDir("../../frontend/src", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".ts") || d.Name() == "logo.ts" {
			return err
		}
		for i, line := range strings.Split(read(t, path), "\n") {
			if m := colour.FindString(line); m != "" {
				t.Errorf("%s:%d hard-coded colour %s", path, i+1, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

const markPath = "M0 -38.2L36.33 -11.8L22.45 30.9L-22.45 30.9L-36.33 -11.8Z"

func TestBranding(t *testing.T) {
	icon := read(t, "static/favicon.svg")
	for _, want := range []string{markPath, "#C9A227"} {
		if !strings.Contains(icon, want) {
			t.Errorf("favicon.svg lacks %q", want)
		}
	}
	html := read(t, "static/index.html")
	for _, want := range []string{`rel="icon"`, "favicon.svg", "<title>Pentaflake Admin</title>"} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html lacks %q", want)
		}
	}
	err := filepath.WalkDir("../../frontend/src", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.Contains(read(t, path), "PubObs") {
			t.Errorf("%s still says PubObs", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLiterataBundled(t *testing.T) {
	for _, subset := range []string{"latin", "latin-ext", "cyrillic", "cyrillic-ext"} {
		for _, style := range []string{"normal", "italic"} {
			name := "fonts/literata-" + subset + "-wght-" + style + ".woff2"
			if b, err := fs.ReadFile(FS(), name); err != nil || len(b) == 0 {
				t.Errorf("%s not embedded: %v", name, err)
			}
		}
	}
	html := read(t, "static/index.html")
	for _, want := range []string{"font-family: 'Literata'", "unicode-range", "U+401-44F", "font-style: italic"} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html lacks %q", want)
		}
	}
	if !strings.Contains(read(t, "../../frontend/src/reader-styles.ts"), "'Literata'") {
		t.Error("reader-styles.ts does not use Literata")
	}
}

// Every synced vault uploads Obsidian's own stylesheet, which sets
// .markdown-preview-view { font-family: var(--font-text) }. Literata has to sit
// inside that variable chain, behind a font the user or a theme chose.
func TestLiterataSurvivesObsidianDefaults(t *testing.T) {
	want := "--font-text: var(--font-text-override, '??'), var(--font-text-theme, '??'), 'Literata', Georgia, serif;"
	if !strings.Contains(read(t, "../../frontend/src/reader-styles.ts"), want) {
		t.Errorf("reader-styles.ts lacks %q", want)
	}
}
