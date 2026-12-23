// Command snapshot-store keeps one-commit Git snapshots for a short time: uploads over plain HTTP from the
// orchestration filter, read-only clones over TLS.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/HMetcalfeW/drydock/internal/snapshotstore"
)

const (
	writeAddrVar = "DRYDOCK_SNAPSHOT_WRITE_ADDR"
	readAddrVar  = "DRYDOCK_SNAPSHOT_READ_ADDR"
	rootVar      = "DRYDOCK_SNAPSHOT_ROOT"
	certVar      = "DRYDOCK_SNAPSHOT_CERT"
	limitVar     = "DRYDOCK_SNAPSHOT_LIMIT_MIB"
	storageVar   = "DRYDOCK_SNAPSHOT_STORAGE_MIB"
	keepVar      = "DRYDOCK_SNAPSHOT_KEEP_MINUTES"

	defaultCert = "/run/servicedns.podcert.ate.dev/credential-bundle.pem"

	sweepEvery      = time.Minute
	shutdownTimeout = 10 * time.Second
	// The longest upload the chart allows; the filter applies the operator's own, shorter bound.
	uploadTimeout = time.Hour
)

type config struct {
	writeAddr, readAddr, cert string
	sweepEvery                time.Duration
	store                     snapshotstore.Config
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Getenv, slog.Default(), func(net.Addr, net.Addr) {})
	stop()
	if err != nil {
		slog.Default().Error("snapshot store stopped", "func", "main", "error", err)
		os.Exit(1)
	}
}

// run serves until ctx ends. listening is told the two addresses once both are open.
func run(ctx context.Context, getenv func(string) string, logger *slog.Logger, listening func(write, read net.Addr)) error {
	cfg, err := parse(getenv)
	if err != nil {
		return err
	}
	return serve(ctx, cfg, logger, listening)
}

func serve(ctx context.Context, cfg config, logger *slog.Logger, listening func(write, read net.Addr)) error {
	cfg.store.Logger = logger
	certificate, err := snapshotstore.Certificate(cfg.cert, logger)
	if err != nil {
		return fmt.Errorf("%s: %w", certVar, err)
	}
	store, err := snapshotstore.New(cfg.store)
	if err != nil {
		return fmt.Errorf("%s %s: %w", rootVar, cfg.store.Root, err)
	}
	var listener net.ListenConfig
	writes, err := listener.Listen(ctx, "tcp", cfg.writeAddr)
	if err != nil {
		return fmt.Errorf("%s: %w", writeAddrVar, err)
	}
	defer func() { _ = writes.Close() }()
	reads, err := listener.Listen(ctx, "tcp", cfg.readAddr)
	if err != nil {
		return fmt.Errorf("%s: %w", readAddrVar, err)
	}
	defer func() { _ = reads.Close() }()

	// Ending uploads ends the git commands that check them. A clone that is running has the shutdown time.
	uploads, stopUploads := context.WithCancel(context.Background())
	defer stopUploads()
	downloads, stopDownloads := context.WithCancel(context.Background())
	defer stopDownloads()
	writer, reader := servers(uploads, downloads, store, certificate)

	failed := make(chan error, 2)
	go func() { failed <- writer.Serve(writes) }()
	go func() { failed <- reader.ServeTLS(reads, "", "") }()
	listening(writes.Addr(), reads.Addr())

	sweep := time.NewTicker(cfg.sweepEvery)
	defer sweep.Stop()
	for serving := true; serving; {
		select {
		case <-sweep.C:
			store.Sweep()
		case err = <-failed:
			serving = false
		case <-ctx.Done():
			serving = false
		}
	}
	stopUploads()
	return errors.Join(err, shutDown(writer, reader))
}

// servers are the two listeners' servers. The requests of each end with its context.
func servers(uploads, downloads context.Context, store *snapshotstore.Store,
	certificate func(*tls.ClientHelloInfo) (*tls.Certificate, error),
) (writer, reader *http.Server) {
	server := func(base context.Context, handler http.Handler, read, write time.Duration) *http.Server {
		return &http.Server{
			Handler:           handler,
			BaseContext:       func(net.Listener) context.Context { return base },
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       read,
			WriteTimeout:      write,
			IdleTimeout:       30 * time.Second,
			MaxHeaderBytes:    32 << 10,
		}
	}
	writer = server(uploads, store.WriteHandler(), uploadTimeout, uploadTimeout+10*time.Minute)
	reader = server(downloads, store.ReadHandler(), 30*time.Second, 6*time.Minute)
	reader.TLSConfig = &tls.Config{GetCertificate: certificate, MinVersion: tls.VersionTLS12}
	return writer, reader
}

// shutDown stops the servers at the same time, so that neither takes requests while the other drains.
func shutDown(servers ...*http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	stopped := make(chan error)
	for _, s := range servers {
		go func() {
			err := s.Shutdown(ctx)
			if err != nil {
				err = errors.Join(err, s.Close())
			}
			stopped <- err
		}()
	}
	var all error
	for range servers {
		all = errors.Join(all, <-stopped)
	}
	return all
}

// parse reads the environment. An error names the variable.
func parse(getenv func(string) string) (config, error) {
	or := func(name, fallback string) string {
		if value := getenv(name); value != "" {
			return value
		}
		return fallback
	}
	cfg := config{
		writeAddr:  or(writeAddrVar, ":8080"),
		readAddr:   or(readAddrVar, ":8443"),
		cert:       or(certVar, defaultCert),
		sweepEvery: sweepEvery,
	}
	cfg.store.Root = getenv(rootVar)
	// The root is emptied at start.
	if !filepath.IsAbs(cfg.store.Root) || filepath.Clean(cfg.store.Root) == "/" {
		return config{}, fmt.Errorf("%s must be set to an absolute directory other than /", rootVar)
	}
	var keep int
	for _, v := range []struct {
		name     string
		min, max int
		into     *int
	}{
		{limitVar, 1, 102400, &cfg.store.LimitMiB},
		{storageVar, 64, 102400, &cfg.store.StorageMiB},
		{keepVar, 5, 1440, &keep},
	} {
		n, err := strconv.Atoi(getenv(v.name))
		if err != nil || n < v.min || n > v.max {
			return config{}, fmt.Errorf("%s must be set to a whole number from %d to %d", v.name, v.min, v.max)
		}
		*v.into = n
	}
	cfg.store.Keep = time.Duration(keep) * time.Minute
	return cfg, nil
}
