package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openeverest/plugin-metrics/backend/internal/dashboard"
	"github.com/openeverest/plugin-metrics/backend/internal/resources"
	"github.com/openeverest/plugin-metrics/backend/internal/source"
)

const defaultK8sCluster = "main"

type server struct {
	everest    *everestClient
	dashboards *dashboard.Loader
	sources    []source.Source
	// resources charts the instance's pod CPU and memory; nil disables it.
	resources resourceUsage
}

// resourceUsage serves the pod CPU and memory panels every dashboard starts with.
type resourceUsage interface {
	Panels(ctx context.Context, target source.Target) ([]resources.Panel, error)
	QueryRange(ctx context.Context, target source.Target, panelID string, window source.Window) ([]source.Series, error)
}

type instanceRef struct {
	k8sCluster string
	namespace  string
	name       string
}

type sourceInfo struct {
	Type string `json:"type"`
	// Explorable means users can chart any of the instance's raw metrics.
	Explorable bool `json:"explorable"`
	source.Status
}

type panelInfo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Unit  string `json:"unit"`
	// Source is set when the panel is read from another source than the
	// dashboard's, whatever that one's status.
	Source string `json:"source,omitempty"`
}

type dashboardResponse struct {
	Source sourceInfo  `json:"source"`
	Panels []panelInfo `json:"panels"`
}

type panelDataResponse struct {
	Series []source.Series `json:"series"`
}

type metricsResponse struct {
	Metrics []source.Metric `json:"metrics"`
}

func badRequest(message string) error {
	return &statusError{status: http.StatusBadRequest, message: message}
}

// delegatedTokenHeader carries, on every request core's plugin proxy
// forwards for a signed-in user, the delegated user token core mints for that
// request. The proxy drops any value the caller sent.
const delegatedTokenHeader = "OpenEverest-Delegated-Token"

// userToken returns the token to call the OpenEverest API with as the caller:
// the delegated user token core's plugin proxy forwards, or, for a request
// that did not come through the proxy (such as one through a port-forward
// during development), its own bearer token. The proxy never forwards the
// caller's Authorization header.
func userToken(r *http.Request) (string, error) {
	if v := strings.TrimSpace(r.Header.Get(delegatedTokenHeader)); v != "" {
		return v, nil
	}
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && strings.TrimSpace(token) != "" {
		return strings.TrimSpace(token), nil
	}
	return "", &statusError{status: http.StatusUnauthorized, message: "missing auth token"}
}

func parseInstanceRef(r *http.Request) (instanceRef, error) {
	q := r.URL.Query()
	ref := instanceRef{
		k8sCluster: q.Get("k8sCluster"),
		namespace:  q.Get("namespace"),
		name:       q.Get("instance"),
	}
	if ref.k8sCluster == "" {
		ref.k8sCluster = defaultK8sCluster
	}
	if len(validation.IsDNS1123Subdomain(ref.k8sCluster)) > 0 {
		return ref, badRequest("invalid k8sCluster")
	}
	if len(validation.IsDNS1123Label(ref.namespace)) > 0 {
		return ref, badRequest("invalid namespace")
	}
	if len(validation.IsDNS1123Subdomain(ref.name)) > 0 {
		return ref, badRequest("invalid instance")
	}
	return ref, nil
}

// authorize resolves the target instance as the calling user.
func (s *server) authorize(r *http.Request) (source.Target, *instance, error) {
	token, err := userToken(r)
	if err != nil {
		return source.Target{}, nil, err
	}
	ref, err := parseInstanceRef(r)
	if err != nil {
		return source.Target{}, nil, err
	}
	in, err := s.everest.getInstance(r.Context(), token, ref)
	if err != nil {
		return source.Target{}, nil, err
	}
	return source.Target{
		Namespace:              ref.namespace,
		Instance:               ref.name,
		MonitoringDestinations: in.monitoringDestinations(),
	}, in, nil
}

// candidateSources orders the sources the provider's dashboard has queries
// for first, keeping the configured order otherwise. An instance several
// systems monitor then gets its dashboard, and an unmonitored one is told
// about the system its dashboard expects.
func (s *server) candidateSources(provider string) []source.Source {
	d, _ := s.dashboards.Catalog().ForProvider(provider)
	used, unused := []source.Source{}, []source.Source{}
	for _, src := range s.sources {
		if d.Uses(src.Type()) {
			used = append(used, src)
		} else {
			unused = append(unused, src)
		}
	}
	return append(used, unused...)
}

// activeSource returns the first candidate source monitoring the target. When
// none does, it returns the status that says best why there is nothing to show:
// that the metrics go elsewhere, or else the first candidate's.
func (s *server) activeSource(ctx context.Context, target source.Target, provider string) (source.Source, source.Status, error) {
	candidates := s.candidateSources(provider)
	var unmonitored source.Source
	var why source.Status
	for i, src := range candidates {
		status, err := src.Status(ctx, target)
		if err != nil {
			log.Printf("%s status for %s/%s: %v", src.Type(), target.Namespace, target.Instance, err)
			return nil, source.Status{}, &statusError{status: http.StatusBadGateway, message: "failed to check monitoring status"}
		}
		if status.Enabled {
			return src, status, nil
		}
		if i == 0 || (status.Reason == source.ReasonExportedOTLP && why.Reason != source.ReasonExportedOTLP) {
			unmonitored, why = src, status
		}
	}
	return unmonitored, why, nil
}

// GET /api/dashboard?k8sCluster=&namespace=&instance=
func (s *server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	target, in, err := s.authorize(r)
	if err != nil {
		writeError(w, err)
		return
	}
	src, status, err := s.activeSource(r.Context(), target, in.Spec.ProviderRef.Name)
	if err != nil {
		writeError(w, err)
		return
	}

	response := dashboardResponse{Source: sourceInfo{Type: src.Type(), Status: status}, Panels: s.resourcePanels(r.Context(), target)}
	_, response.Source.Explorable = src.(source.Explorer)
	if d, ok := s.dashboards.Catalog().ForProvider(in.Spec.ProviderRef.Name); ok && status.Enabled {
		for _, panel := range d.Panels {
			if _, ok := panel.Queries[src.Type()]; ok {
				response.Panels = append(response.Panels, panelInfo{ID: panel.ID, Title: panel.Title, Unit: panel.Unit})
			}
		}
	}
	writeJSON(w, response)
}

// resourcePanels lists the pod CPU and memory panels, or none when they can't
// be shown; their absence never fails the dashboard.
func (s *server) resourcePanels(ctx context.Context, target source.Target) []panelInfo {
	panels := []panelInfo{}
	if s.resources == nil {
		return panels
	}
	found, err := s.resources.Panels(ctx, target)
	if err != nil {
		log.Printf("pod resources of %s/%s: %v", target.Namespace, target.Instance, err)
		return panels
	}
	for _, panel := range found {
		panels = append(panels, panelInfo{ID: panel.ID, Title: panel.Title, Unit: panel.Unit, Source: resources.SourceType})
	}
	return panels
}

// GET /api/panels/{panel}?k8sCluster=&namespace=&instance=&range=
func (s *server) handlePanel(w http.ResponseWriter, r *http.Request) {
	window, err := parseWindow(r.URL.Query().Get("range"), time.Now())
	if err != nil {
		writeError(w, err)
		return
	}
	target, in, err := s.authorize(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if strings.HasPrefix(r.PathValue("panel"), resources.PanelPrefix) {
		s.handleResourcePanel(w, r, target, window)
		return
	}
	src, status, err := s.activeSource(r.Context(), target, in.Spec.ProviderRef.Name)
	if err != nil {
		writeError(w, err)
		return
	}
	if !status.Enabled {
		writeError(w, &statusError{status: http.StatusConflict, message: "no monitoring source collects metrics for this instance"})
		return
	}
	target.Scope = status.Scope

	d, _ := s.dashboards.Catalog().ForProvider(in.Spec.ProviderRef.Name)
	panel, ok := d.Panel(r.PathValue("panel"))
	query, hasQuery := panel.Queries[src.Type()]
	if !ok || !hasQuery {
		writeError(w, &statusError{status: http.StatusNotFound, message: "unknown panel"})
		return
	}

	series, err := src.QueryRange(r.Context(), target, query, window)
	if err != nil {
		log.Printf("%s query for panel %q of %s/%s: %v", src.Type(), panel.ID, target.Namespace, target.Instance, err)
		writeError(w, &statusError{status: http.StatusBadGateway, message: "metrics query failed"})
		return
	}
	writeJSON(w, panelDataResponse{Series: series})
}

// handleResourcePanel serves a pod CPU or memory panel. It needs no monitoring
// source for the instance: the cluster's Prometheus scrapes every pod.
func (s *server) handleResourcePanel(w http.ResponseWriter, r *http.Request, target source.Target, window source.Window) {
	if s.resources == nil {
		writeError(w, &statusError{status: http.StatusNotFound, message: "unknown panel"})
		return
	}
	panelID := r.PathValue("panel")
	series, err := s.resources.QueryRange(r.Context(), target, panelID, window)
	if errors.Is(err, resources.ErrUnknownPanel) {
		writeError(w, &statusError{status: http.StatusNotFound, message: "unknown panel"})
		return
	}
	if err != nil {
		log.Printf("query for panel %q of %s/%s: %v", panelID, target.Namespace, target.Instance, err)
		writeError(w, &statusError{status: http.StatusBadGateway, message: "metrics query failed"})
		return
	}
	writeJSON(w, panelDataResponse{Series: series})
}

// explorer returns the source monitoring the target if it can explore raw metrics.
func (s *server) explorer(r *http.Request) (source.Explorer, source.Target, error) {
	target, in, err := s.authorize(r)
	if err != nil {
		return nil, target, err
	}
	src, status, err := s.activeSource(r.Context(), target, in.Spec.ProviderRef.Name)
	if err != nil {
		return nil, target, err
	}
	explorer, ok := src.(source.Explorer)
	if !status.Enabled || !ok {
		return nil, target, &statusError{status: http.StatusConflict, message: "no monitoring source can explore this instance's metrics"}
	}
	target.Scope = status.Scope
	return explorer, target, nil
}

// GET /api/metrics?k8sCluster=&namespace=&instance=
func (s *server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	explorer, target, err := s.explorer(r)
	if err != nil {
		writeError(w, err)
		return
	}
	metrics, err := explorer.ListMetrics(r.Context(), target)
	if err != nil {
		log.Printf("list metrics of %s/%s: %v", target.Namespace, target.Instance, err)
		writeError(w, &statusError{status: http.StatusBadGateway, message: "listing metrics failed"})
		return
	}
	writeJSON(w, metricsResponse{Metrics: metrics})
}

// GET /api/explore?k8sCluster=&namespace=&instance=&metric=&type=&range=
func (s *server) handleExplore(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	window, err := parseWindow(q.Get("range"), time.Now())
	if err != nil {
		writeError(w, err)
		return
	}
	metric := source.Metric{Name: q.Get("metric"), Type: q.Get("type")}
	if !validMetric(metric) {
		writeError(w, badRequest("invalid metric or type"))
		return
	}
	explorer, target, err := s.explorer(r)
	if err != nil {
		writeError(w, err)
		return
	}
	exploration, err := explorer.ExploreMetric(r.Context(), target, metric, window)
	if err != nil {
		log.Printf("explore %s of %s/%s: %v", metric.Name, target.Namespace, target.Instance, err)
		writeError(w, &statusError{status: http.StatusBadGateway, message: "metrics query failed"})
		return
	}
	writeJSON(w, exploration)
}

var metricTypes = map[string]bool{
	source.MetricCounter: true, source.MetricGauge: true, source.MetricHistogram: true,
	source.MetricSummary: true, source.MetricUnknown: true,
}

func validMetric(metric source.Metric) bool {
	return metricTypes[metric.Type] && source.ValidMetricName(metric.Name)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON error: %v", err)
	}
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	msg := "internal error"
	var se *statusError
	if errors.As(err, &se) {
		status, msg = se.status, se.message
	} else {
		log.Printf("request failed: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
