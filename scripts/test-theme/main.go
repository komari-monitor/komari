// Command test-theme prepares the two embed inputs for backend integration tests.
package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"github.com/klauspost/compress/zstd"
	"os"
	"path/filepath"
)

func main() {
	if err := prepare("web/public/defaultTheme"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func prepare(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	var buf bytes.Buffer
	pack := tar.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{{"index.html", "<html lang=\"en\"><head></head><body>Komari backend test fixture</body></html>"}, {"assets/about-D4JKo971.css", "body{}"}} {
		if err := pack.WriteHeader(&tar.Header{Name: f.name, Mode: 0644, Size: int64(len(f.body))}); err != nil {
			return err
		}
		if _, err := pack.Write([]byte(f.body)); err != nil {
			return err
		}
	}
	if err := pack.Close(); err != nil {
		return err
	}
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		return err
	}
	defer encoder.Close()
	if err = writeMissing(filepath.Join(dir, "dist.tar.zst"), encoder.EncodeAll(buf.Bytes(), nil)); err != nil {
		return err
	}
	return writeMissing(filepath.Join(dir, "komari-theme.json"), []byte(`{"short":"default","name":"Backend test fixture"}`))
}

func writeMissing(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}
