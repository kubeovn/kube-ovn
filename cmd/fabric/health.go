package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sync/errgroup"

	"github.com/kubeovn/kube-ovn/v2/internal/control"
	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/installer"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

// Probes are served only on host loopback. A bind failure must prevent the
// component from starting with another process answering its probes.
func serveHealth(ctx context.Context, port int, handler http.Handler, start func(context.Context) error) error {
	listener, err := net.Listen("tcp", loopback+strconv.Itoa(port))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: probeTimeout, WriteTimeout: 2 * probeTimeout, IdleTimeout: probeTimeout}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	if start != nil {
		group.Go(func() error {
			defer cancel()
			return start(ctx)
		})
	}
	group.Go(func() error {
		stop := context.AfterFunc(ctx, func() { _ = server.Close() })
		defer stop()
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	return group.Wait()
}

func checkHealth(check func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), probeTimeout)
		defer cancel()
		if err := check(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

func nodeHealth(role, run string) http.Handler {
	mux := http.NewServeMux()
	socket := filepath.Join(run, wire.SocketName)
	mux.HandleFunc("GET "+healthPath, checkHealth(func(ctx context.Context) error {
		// The installer can wait for the agent to recover without restarting.
		if role == roleInstaller {
			return nil
		}
		_, err := wire.CallContext(ctx, socket, wire.Request{Command: wire.CommandPing})
		return err
	}))
	mux.HandleFunc("GET "+control.ReadyPath, checkHealth(func(ctx context.Context) error {
		if role == roleInstaller {
			if _, err := os.Stat(filepath.Join(run, installer.MarkerFile)); err != nil {
				return err
			}
		}
		_, err := wire.CallContext(ctx, socket, wire.Request{Command: wire.CommandStatus})
		return err
	}))
	return mux
}

func datapathHealth(run string, databases *db.Databases) http.Handler {
	const ovnController = "controller"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+healthPath, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for base, name := range map[string]string{db.OVSBase: db.OVS, db.NBBase: db.NB, db.SBBase: db.SB} {
		mux.HandleFunc("GET "+healthPath+"/"+base, checkHealth(func(ctx context.Context) error {
			return databases.Probe(ctx, name)
		}))
	}
	for _, name := range []string{"vswitchd", "northd", ovnController} {
		mux.HandleFunc("GET "+healthPath+"/"+name, checkHealth(func(ctx context.Context) error {
			return datapath.CheckDaemon(ctx, run, name)
		}))
	}
	mux.HandleFunc("GET "+control.ReadyPath, checkHealth(func(ctx context.Context) error {
		// A chassis row can outlive the controller that registered it.
		if err := datapath.CheckDaemon(ctx, run, ovnController); err != nil {
			return err
		}
		return datapath.Ready(ctx, databases, run)
	}))
	return mux
}
