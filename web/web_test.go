package web

import (
	"io/fs"
	"testing"
)

func TestFilesContainsApplicationAssets(t *testing.T) {
	for _, name := range []string{
		"index.html",
		"styles.css",
		"api.js",
		"app.js",
		"state.js",
		"assets/unwind.svg",
	} {
		t.Run(name, func(t *testing.T) {
			info, err := fs.Stat(Files, name)
			if err != nil {
				t.Fatalf("stat embedded asset: %v", err)
			}
			if info.Size() == 0 {
				t.Fatal("embedded asset is empty")
			}
		})
	}
}
