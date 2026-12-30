package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"testing"
)

// buildTarGz writes n regular files of size bytes each (zeros) under top/.
func buildTarGz(t *testing.T, top string, n int, size int64) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for i := 0; i < n; i++ {
		h := &tar.Header{Name: fmt.Sprintf("%s/f%d", top, i), Mode: 0o644, Size: size, Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(tw, zeroReader{}, size); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestReadComposeArchiveLimits(t *testing.T) {

	t.Run("within limits", func(t *testing.T) {
		if _, err := readComposeArchive(buildTarGz(t, "app", 3, 10)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("too many entries", func(t *testing.T) {
		_, err := readComposeArchive(buildTarGz(t, "app", maxComposeEntries+1, 0))
		if !errors.Is(err, errComposeLimit) {
			t.Fatalf("got %v, want errComposeLimit", err)
		}
	})

	t.Run("expands past the limit", func(t *testing.T) {
		data := buildTarGz(t, "app", 3, 100<<20)
		if int64(len(data)) > maxComposeArchive {
			t.Fatalf("test archive is %d bytes compressed; expected it to be small", len(data))
		}
		_, err := readComposeArchive(data)
		if !errors.Is(err, errComposeLimit) {
			t.Fatalf("got %v, want errComposeLimit", err)
		}
	})

	t.Run("not gzip", func(t *testing.T) {
		_, err := readComposeArchive([]byte("plain text, not an archive"))
		if err == nil || errors.Is(err, errComposeLimit) {
			t.Fatalf("got %v, want a format error", err)
		}
	})
}
