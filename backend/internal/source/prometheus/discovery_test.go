package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openeverest/plugin-metrics/backend/internal/source"
)

func object(apiVersion, kind, name string, labels map[string]string, spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	obj.SetNamespace("db")
	obj.SetName(name)
	obj.SetLabels(labels)
	if spec != nil {
		obj.Object["spec"] = spec
	}
	return obj
}

func serviceMonitor(name string, labels map[string]string, spec map[string]any) *unstructured.Unstructured {
	return object("monitoring.coreos.com/v1", "ServiceMonitor", name, labels, spec)
}

func service(name string, labels map[string]string) *unstructured.Unstructured {
	return object("v1", "Service", name, labels, nil)
}

var openEverestInstanceLabel = map[string]string{"core.openeverest.io/instance": "vectors"}

func TestJobsFromOperatorMonitors(t *testing.T) {
	kube := fakeKube(
		// An operator-made PodMonitor the provider labelled for the instance.
		podMonitor("vectors", map[string]string{"app.kubernetes.io/managed-by": "mssql-operator", "core.openeverest.io/instance": "vectors"}),
		// Matches both conventions; must count once.
		podMonitor("vectors-metrics", map[string]string{
			"app.kubernetes.io/managed-by": "everest", "app.kubernetes.io/instance": "vectors", "core.openeverest.io/instance": "vectors",
		}),
		serviceMonitor("vectors-metrics-sm", openEverestInstanceLabel, map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "exporter"}},
		}),
		serviceMonitor("vectors-labelled-job", openEverestInstanceLabel, map[string]any{
			"jobLabel": "team",
			"selector": map[string]any{"matchExpressions": []any{
				map[string]any{"key": "tier", "operator": "In", "values": []any{"db"}},
			}},
		}),
		serviceMonitor("other-instance", map[string]string{"core.openeverest.io/instance": "other"}, map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "other"}},
		}),
		service("vectors-exporter", map[string]string{"app": "exporter"}),
		service("vectors-db", map[string]string{"tier": "db", "team": "search"}),
		service("unrelated", map[string]string{"app": "other"}),
	)

	jobs, err := New("http://prometheus", kube).jobs(context.Background(), target)
	require.NoError(t, err)
	assert.Equal(t, []string{"db/vectors", "db/vectors-metrics", "search", "vectors-exporter"}, jobs.direct)
	assert.Empty(t, jobs.otel)
}

func TestServiceMonitorsAloneEnableMonitoring(t *testing.T) {
	kube := fakeKube(
		serviceMonitor("vectors", openEverestInstanceLabel, map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "exporter"}},
		}),
		service("vectors-exporter", map[string]string{"app": "exporter"}),
	)
	status, err := New("http://prometheus", kube).Status(context.Background(), target)
	require.NoError(t, err)
	assert.True(t, status.Enabled)
}

func vmServiceScrape(name string, labels map[string]string, spec map[string]any) *unstructured.Unstructured {
	return object("operator.victoriametrics.com/v1beta1", "VMServiceScrape", name, labels, spec)
}

// A provider targeting VictoriaMetrics takes ownership of the VMServiceScrape
// converted from the operator's own ServiceMonitor, stamping it with the
// instance labels the plain ServiceMonitor never gets (it only carries
// whatever label is needed to satisfy its Prometheus's serviceMonitorSelector,
// e.g. "release"). The VMServiceScrape is therefore the only monitor the
// everest-labels convention can match in a VictoriaMetrics-only environment.
func TestVMServiceScrapesAloneEnableMonitoring(t *testing.T) {
	kube := fakeKube(
		serviceMonitor("vectors-metrics", map[string]string{"release": "kube-prometheus-stack"}, map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "exporter"}},
		}),
		vmServiceScrape("vectors-metrics", openEverestInstanceLabel, map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "exporter"}},
		}),
		service("vectors-exporter", map[string]string{"app": "exporter"}),
	)
	status, err := New("http://prometheus", kube).Status(context.Background(), target)
	require.NoError(t, err)
	assert.Equal(t, source.Status{Enabled: true, Scope: scope{jobs: []string{"vectors-exporter"}}}, status)
}

func monitoringClass(name, controller string) *unstructured.Unstructured {
	class := object("monitoring.openeverest.io/v1alpha1", "MonitoringClass", name, nil, map[string]any{"controllerName": controller})
	class.SetNamespace("")
	return class
}

func extensionPodMonitor(name, class string) *unstructured.Unstructured {
	return podMonitor(name, map[string]string{"core.openeverest.io/instance": "vectors", "monitoring.openeverest.io/class": class})
}

// monitoring-otel's PodMonitors are for its own collector: Prometheus has
// their series only when it selects every PodMonitor.
func TestStatusOfOTelMonitors(t *testing.T) {
	const scraped, notScraped = `[{"metric":{},"value":[0,"1"]}]`, `[]`
	classes := []runtime.Object{
		monitoringClass("prometheus", "openeverest.io/monitoring-prometheus"),
		monitoringClass("otlp", "openeverest.io/monitoring-otel"),
	}
	otel := extensionPodMonitor("vectors-otel", "otlp")

	tests := map[string]struct {
		monitors []runtime.Object
		up       string
		want     source.Status
	}{
		"only OTel, not scraped": {
			monitors: []runtime.Object{otel}, up: notScraped,
			want: source.Status{Reason: source.ReasonExportedOTLP},
		},
		"only OTel, scraped by Prometheus too": {
			monitors: []runtime.Object{otel}, up: scraped,
			want: source.Status{Enabled: true, Scope: scope{jobs: []string{"db/vectors-otel"}}},
		},
		"next to Prometheus, counts each series once": {
			monitors: []runtime.Object{otel, extensionPodMonitor("vectors-prometheus", "prometheus")}, up: scraped,
			want: source.Status{Enabled: true, Scope: scope{jobs: []string{"db/vectors-prometheus"}}},
		},
		"class deleted": {
			monitors: []runtime.Object{extensionPodMonitor("vectors-gone", "gone")}, up: notScraped,
			want: source.Status{Enabled: true, Scope: scope{jobs: []string{"db/vectors-gone"}}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, `up{namespace="db",job=~"db/vectors-otel"}`, r.URL.Query().Get("query"))
				_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":` + tt.up + `}}`))
			}))
			defer prom.Close()

			status, err := New(prom.URL, fakeKube(append(tt.monitors, classes...)...)).Status(context.Background(), target)
			require.NoError(t, err)
			assert.Equal(t, tt.want, status)
		})
	}
}
