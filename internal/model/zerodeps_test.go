package model

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestZeroDependencies(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	require := regexp.MustCompile(`(?m)^[\t ]*require\b`)
	for {
		path := filepath.Join(dir, "go.mod")
		data, err := os.ReadFile(path)
		if err == nil {
			if require.Match(data) {
				t.Fatalf("%s contains a require directive", path)
			}
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
