package filebrowser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestViewSVG(t *testing.T) {
	b := New(nil)
	dir := t.TempDir()

	small := filepath.Join(dir, "a.svg")
	src := `<svg xmlns="http://www.w3.org/2000/svg"/>`
	if err := os.WriteFile(small, []byte(src), 0o640); err != nil {
		t.Fatal(err)
	}
	v, err := b.View(small)
	if err != nil {
		t.Fatal(err)
	}
	if v.Type != "text" || v.Content != src || v.ETag == "" {
		t.Fatalf("small svg view = %+v", v)
	}

	big := filepath.Join(dir, "B.SVG")
	body := `<svg xmlns="http://www.w3.org/2000/svg">` + strings.Repeat(" ", maxFileSize) + `</svg>`
	if err := os.WriteFile(big, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	v, err = b.View(big)
	if err != nil {
		t.Fatal(err)
	}
	if v.Type != "image" || v.Mime != "image/svg+xml" || v.Content != "" {
		t.Fatalf("big svg view = %+v", v)
	}
}
