// Command restate-keygen makes Restate's request identity key: an ed25519
// private key, PKCS#8 PEM, written to the path given with mode 0600, unless a
// key is already there. Restate's image runs it at startup
// (restate-entrypoint.sh), so the key is made on Restate's volume and never
// leaves it; Restate logs the public half (kid: publickeyv1_...), which is what
// the flows service checks requests against (RESTATE_IDENTITY_KEYS).
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: restate-keygen <path>")
		os.Exit(2)
	}
	made, err := ensureKey(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "restate-keygen:", err)
		os.Exit(1)
	}
	if made {
		fmt.Println("restate-keygen: made a new request identity key at", os.Args[1])
	}
}

// ensureKey writes a new key at path unless a file is already there, and says
// whether it made one.
func ensureKey(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return false, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	// Written whole to a temporary file, flushed, then renamed and the directory
	// flushed, so after a crash the key is there complete or not at all (never an
	// empty file, which the check above would keep).
	tmp := path + ".tmp"
	if err := writeSynced(tmp, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, err
	}
	return true, syncDir(filepath.Dir(path))
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
