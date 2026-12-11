package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
)

// pprofServer manages an optional loopback-only net/http/pprof listener for
// makod, hot-reloaded whenever config.json's pprof_addr changes.
type pprofServer struct {
	mu       sync.Mutex
	override string
	addr     string
	bound    string
	ln       net.Listener
	srv      *http.Server
}

// SetPprofOverride pins the daemon's pprof listen address from a CLI flag or
// MAKOD_PPROF environment variable, taking precedence over config.json.
func (d *Daemon) SetPprofOverride(addr string) {
	d.pprof.mu.Lock()
	d.pprof.override = addr
	d.pprof.mu.Unlock()
}

// PprofAddr returns the actual bound loopback address of makod's pprof server,
// or "" when pprof is disabled.
func (d *Daemon) PprofAddr() string {
	d.pprof.mu.Lock()
	defer d.pprof.mu.Unlock()
	return d.pprof.bound
}

func (d *Daemon) syncPprof() {
	d.pprof.sync(d.config().PprofAddr, d.log)
}

func (p *pprofServer) sync(cfgAddr string, log *slog.Logger) {
	p.mu.Lock()
	want := cfgAddr
	if p.override != "" {
		want = p.override
	}
	norm, err := config.ValidatePprofAddr(want)
	if err != nil {
		p.mu.Unlock()
		if log != nil {
			log.Warn("pprof: ignoring invalid address", "addr", want, "err", err)
		}
		return
	}
	if norm == p.addr && (norm == "" || p.srv != nil) {
		p.mu.Unlock()
		return
	}
	oldSrv, oldLn := p.srv, p.ln
	p.srv, p.ln, p.addr, p.bound = nil, nil, "", ""
	p.mu.Unlock()

	shutdownPprof(oldSrv, oldLn)
	if norm == "" {
		if oldSrv != nil && log != nil {
			log.Info("pprof stopped")
		}
		return
	}

	ln, err := net.Listen("tcp", norm)
	if err != nil {
		if log != nil {
			log.Warn("pprof listen failed", "addr", norm, "err", err)
		}
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	p.mu.Lock()
	p.addr = norm
	p.bound = ln.Addr().String()
	p.ln = ln
	p.srv = srv
	bound := p.bound
	p.mu.Unlock()

	if log != nil {
		log.Info("pprof listening", "addr", bound)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			if log != nil {
				log.Warn("pprof server exited", "addr", bound, "err", err)
			}
		}
	}()
}

func (p *pprofServer) close() {
	p.mu.Lock()
	srv, ln := p.srv, p.ln
	p.srv, p.ln, p.addr, p.bound = nil, nil, "", ""
	p.mu.Unlock()
	shutdownPprof(srv, ln)
}

func shutdownPprof(srv *http.Server, ln net.Listener) {
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
}
