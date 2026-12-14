package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/council/imgimport"
)

// newCouncilImageImporterCmd is "tnctl council image-importer": the strictly-scoped in-VM OCI
// image importer that replaces the local Docker registry on shared-desktop bots while keeping
// invariant I6 intact (only teknoir.local/<app>:<tag> can be written, listed, or deleted).
func newCouncilImageImporterCmd(_ *cliEnv) *cobra.Command {
	var (
		listenAddr string
		socketPath string
		namespace  string
		maxBytes   int64
		maxImages  int
		timeout    time.Duration
	)
	defaultListen := strings.TrimSpace(os.Getenv("TEKNOIRBOT_IMAGE_IMPORTER_LISTEN"))
	if defaultListen == "" {
		defaultListen = "0.0.0.0:5000"
	}
	defaultSocket := strings.TrimSpace(os.Getenv("TEKNOIRBOT_CONTAINERD_SOCKET"))
	if defaultSocket == "" {
		defaultSocket = "/run/k3s/containerd/containerd.sock"
	}

	cmd := &cobra.Command{
		Use:          "image-importer",
		Short:        "Serve the scoped OCI image importer for teknoir.local/* bot apps",
		Args:         cobra.NoArgs,
		Hidden:       true,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			logf := func(format string, args ...any) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "image-importer: "+format+"\n", args...)
			}
			store, err := imgimport.OpenContainerd(socketPath, namespace)
			if err != nil {
				return err
			}
			defer func() { _ = store.Close() }()

			srv, err := imgimport.New(imgimport.Config{
				Store:     store,
				MaxBytes:  maxBytes,
				MaxImages: maxImages,
				Timeout:   timeout,
				Logf:      logf,
			})
			if err != nil {
				return err
			}
			ln, err := net.Listen("tcp", listenAddr)
			if err != nil {
				return fmt.Errorf("image-importer listen %s: %w", listenAddr, err)
			}
			logf("listening on %s (socket=%s namespace=%s maxBytes=%d maxImages=%d)",
				ln.Addr().String(), socketPath, namespace, maxBytes, maxImages)

			ctx, stop := signalContext(cmd.Context())
			defer stop()

			errCh := make(chan error, 1)
			go func() {
				errCh <- srv.Serve(ln)
			}()

			select {
			case <-ctx.Done():
				shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutCtx)
				return <-errCh
			case err := <-errCh:
				return err
			}
		},
	}
	cmd.Flags().StringVar(&listenAddr, "listen", defaultListen, "TCP address to listen on")
	cmd.Flags().StringVar(&socketPath, "socket", defaultSocket, "containerd Unix socket path")
	cmd.Flags().StringVar(&namespace, "namespace", "k8s.io", "containerd namespace to import into")
	cmd.Flags().Int64Var(&maxBytes, "max-bytes", imgimport.DefaultMaxBytes, "maximum OCI tar archive size in bytes")
	cmd.Flags().IntVar(&maxImages, "max-images", imgimport.DefaultMaxImages, "maximum distinct teknoir.local/* images")
	cmd.Flags().DurationVar(&timeout, "timeout", imgimport.DefaultTimeout, "per-import timeout")
	return cmd
}
