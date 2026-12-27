// toggler serves a small page with on/off switches that scale allowlisted
// Deployments between 0 and 1 replica. Meant to be embedded in Homepage
// via its iframe widget.
//
// Config (env):
//
//	APPS         comma-separated Deployment names that may be toggled (required);
//	             prefix with "<namespace>/" to override NAMESPACE for one entry
//	JOBS         comma-separated CronJob names that may be run on demand (optional)
//	VPN_URL      health URL of the VPN EC2 (e.g. https://host/health); enables the
//	             VPN status row. 200 = running; ec2-start/ec2-stop Jobs = starting/stopping
//	VPN_START_JOB, VPN_STOP_JOB  CronJob names for those states (default ec2-start, ec2-stop)
//	NAMESPACE    namespace of those Deployments (default "default")
//	LISTEN_ADDR  listen address (default ":8080")
//	KUBE_API     API base URL for local dev, e.g. http://127.0.0.1:8001 (kubectl proxy)
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html
var indexHTML []byte

type appStatus struct {
	Name    string `json:"name"`
	State   string `json:"state"` // running | starting | stopping | stopped | unknown
	Ready   int32  `json:"ready"`
	Desired int32  `json:"desired"`
	Error   string `json:"error,omitempty"`
}

type server struct {
	kube        *kubeClient
	namespace   string
	appNS       map[string]string // per-app namespace overrides
	apps        []string
	allowed     map[string]bool
	jobs        []string
	allowedJobs map[string]bool
	vpn         *vpnProbe // nil when VPN_URL is unset
}

func main() {
	apps, appNS := parseApps(splitList(os.Getenv("APPS")))
	if len(apps) == 0 {
		log.Fatal("APPS is required, e.g. APPS=radarr,sonarr,jellyfin")
	}

	kube, err := newKubeClient()
	if err != nil {
		log.Fatal(err)
	}

	s := &server{
		kube:      kube,
		namespace: envOr("NAMESPACE", "default"),
		apps:      apps,
		appNS:     appNS,
		allowed:   make(map[string]bool, len(apps)),
		jobs:      splitList(os.Getenv("JOBS")),
	}
	for _, a := range apps {
		s.allowed[a] = true
	}
	s.allowedJobs = make(map[string]bool, len(s.jobs))
	for _, j := range s.jobs {
		s.allowedJobs[j] = true
	}

	if u := os.Getenv("VPN_URL"); u != "" {
		s.vpn = newVPNProbe(u, envOr("VPN_START_JOB", "ec2-start"), envOr("VPN_STOP_JOB", "ec2-stop"))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /api/vpn", s.handleVPN)
	mux.HandleFunc("GET /api/apps", s.handleList)
	mux.HandleFunc("POST /api/apps/{name}/{action}", s.handleToggle)
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, s.jobs) })
	mux.HandleFunc("POST /api/jobs/{name}", s.handleRunJob)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	srv := &http.Server{
		Addr:              envOr("LISTEN_ADDR", ":8080"),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("listening on %s, namespace=%s, apps=%s", srv.Addr, s.namespace, strings.Join(apps, ","))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}

func (s *server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	out := make([]appStatus, len(s.apps))
	var wg sync.WaitGroup
	for i, name := range s.apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = s.status(r.Context(), name)
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleToggle(w http.ResponseWriter, r *http.Request) {
	// A custom header makes cross-origin requests need a CORS preflight,
	// which this server never approves, so other sites can't toggle apps.
	if r.Header.Get("X-Toggler") != "1" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing X-Toggler header"})
		return
	}

	name := r.PathValue("name")
	if !s.allowed[name] {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown app"})
		return
	}

	var replicas int32
	switch action := r.PathValue("action"); action {
	case "start":
		replicas = 1
	case "stop":
		replicas = 0
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "action must be start or stop"})
		return
	}

	if err := s.kube.scale(r.Context(), s.nsFor(name), name, replicas); err != nil {
		log.Printf("scale %s to %d: %v", name, replicas, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("scaled %s to %d", name, replicas)
	writeJSON(w, http.StatusOK, s.status(r.Context(), name))
}

func (s *server) handleRunJob(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Toggler") != "1" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing X-Toggler header"})
		return
	}

	name := r.PathValue("name")
	if !s.allowedJobs[name] {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown job"})
		return
	}

	// Manual Jobs ignore the CronJob's concurrencyPolicy, so check here.
	active, err := s.kube.jobActive(r.Context(), s.namespace, name)
	if err != nil {
		log.Printf("list jobs for %s: %v", name, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if active {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "already running"})
		return
	}

	jobName, err := s.kube.runCronJob(r.Context(), s.namespace, name)
	if err != nil {
		log.Printf("run cronjob %s: %v", name, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("started job %s from cronjob %s", jobName, name)
	writeJSON(w, http.StatusAccepted, map[string]string{"job": jobName})
}

func (s *server) status(ctx context.Context, name string) appStatus {
	d, err := s.kube.getDeployment(ctx, s.nsFor(name), name)
	if err != nil {
		return appStatus{Name: name, State: "unknown", Error: err.Error()}
	}

	desired := int32(1) // Kubernetes default when spec.replicas is unset
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	st := appStatus{Name: name, Ready: d.Status.ReadyReplicas, Desired: desired}

	switch {
	case desired == 0 && d.Status.Replicas > 0:
		st.State = "stopping"
	case desired == 0:
		st.State = "stopped"
	case d.Status.ReadyReplicas >= desired:
		st.State = "running"
	default:
		st.State = "starting"
	}
	return st
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseApps splits "ns/name" entries into the bare name plus its namespace.
func parseApps(entries []string) ([]string, map[string]string) {
	names := make([]string, 0, len(entries))
	ns := map[string]string{}
	for _, e := range entries {
		if n, name, ok := strings.Cut(e, "/"); ok {
			ns[name] = n
			e = name
		}
		names = append(names, e)
	}
	return names, ns
}

func (s *server) nsFor(name string) string {
	if n, ok := s.appNS[name]; ok {
		return n
	}
	return s.namespace
}
