package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStrmLocalPathAutoPrefix(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "电视剧", "国漫")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "a.strm")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := &App{}
	cfg := &Config{}
	cfg.Strm.OutDir = root

	cases := []struct {
		name   string
		prefix string
		path   string
	}{
		{"no-prefix", "", "/mnt/strm/电视剧/国漫/a.strm"},
		{"wrong-prefix", "/data/strm", "/mnt/strm/电视剧/国漫/a.strm"},
		{"right-prefix", "/mnt/strm", "/mnt/strm/电视剧/国漫/a.strm"},
		{"media-prefix", "/media", "/media/电视剧/国漫/a.strm"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := app.strmLocalPath(cfg, EmbyServer{StrmPrefix: c.prefix}, c.path)
			if got != f {
				t.Fatalf("got %q, want %q", got, f)
			}
		})
	}
}
