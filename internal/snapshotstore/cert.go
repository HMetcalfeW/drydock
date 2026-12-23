package snapshotstore

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"os"
	"sync"
)

// Certificate returns the tls.Config.GetCertificate of the PEM file at path, which holds the key and the
// chain. The file is read at each handshake, so a renewed one is taken up; one that does not parse leaves the
// last good certificate in place. Nothing of the file is logged.
func Certificate(path string, logger *slog.Logger) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), error) {
	var (
		mu       sync.Mutex
		seen     []byte
		current  *tls.Certificate
		firstErr error
	)
	load := func() {
		data, err := os.ReadFile(path) //nolint:gosec // the operator's configured path
		if err == nil && current != nil && bytes.Equal(data, seen) {
			return
		}
		var pair tls.Certificate
		if err == nil {
			seen = data
			pair, err = tls.X509KeyPair(data, data)
		}
		if err != nil {
			firstErr = err
			if current != nil {
				logger.Warn("the certificate was not reloaded; the last one stays", "func", "Certificate")
			}
			return
		}
		current = &pair
	}
	load()
	if current == nil {
		return nil, firstErr
	}
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		load()
		return current, nil
	}, nil
}
