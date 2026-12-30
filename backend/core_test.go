package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openeverest/plugin-metrics/backend/internal/source"
)

func envOf(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func TestLocateCore(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want coreLocation
	}{
		"both variables set": {
			env: map[string]string{
				"OPENEVEREST_URL":       "https://openeverest.example.com/",
				"OPENEVEREST_NAMESPACE": "everest-system",
				"POD_NAMESPACE":         "plugins",
			},
			want: coreLocation{
				URL: "https://openeverest.example.com", URLFrom: "OPENEVEREST_URL",
				Namespace: "everest-system", NamespaceFrom: "OPENEVEREST_NAMESPACE",
			},
		},
		"no URL: core's default Service in OPENEVEREST_NAMESPACE": {
			env: map[string]string{"OPENEVEREST_NAMESPACE": "everest-system", "POD_NAMESPACE": "plugins"},
			want: coreLocation{
				URL:       "http://openeverest-server.everest-system.svc:8080",
				Namespace: "everest-system", NamespaceFrom: "OPENEVEREST_NAMESPACE",
			},
		},
		"no namespace: core runs beside the plugin": {
			env: map[string]string{"OPENEVEREST_URL": "http://core:8080", "POD_NAMESPACE": "openeverest-system"},
			want: coreLocation{
				URL: "http://core:8080", URLFrom: "OPENEVEREST_URL",
				Namespace: "openeverest-system", NamespaceFrom: "POD_NAMESPACE",
			},
		},
		"neither variable: the default Service in the pod's namespace": {
			env: map[string]string{"POD_NAMESPACE": "openeverest-system"},
			want: coreLocation{
				URL:       "http://openeverest-server.openeverest-system.svc:8080",
				Namespace: "openeverest-system", NamespaceFrom: "POD_NAMESPACE",
			},
		},
		"blank values are unset": {
			env: map[string]string{"OPENEVEREST_URL": "  ", "OPENEVEREST_NAMESPACE": " ", "POD_NAMESPACE": " openeverest-system "},
			want: coreLocation{
				URL:       "http://openeverest-server.openeverest-system.svc:8080",
				Namespace: "openeverest-system", NamespaceFrom: "POD_NAMESPACE",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := locateCore(envOf(tt.env))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLocateCoreWithoutNamespaceNamesWhatToSet(t *testing.T) {
	// A URL alone is not enough: the namespace is part of the contract.
	for _, env := range []map[string]string{{}, {"OPENEVEREST_URL": "http://core:8080"}} {
		_, err := locateCore(envOf(env))
		require.Error(t, err)
		for _, name := range []string{"OPENEVEREST_NAMESPACE", "openeverest.namespace", "POD_NAMESPACE"} {
			assert.Contains(t, err.Error(), name)
		}
	}
}

func TestLocateCoreRejectsBadURLs(t *testing.T) {
	for _, raw := range []string{"openeverest-server:8080", "ftp://core", "http://", "http://core/?a=b", "http://core/#x"} {
		_, err := locateCore(envOf(map[string]string{"OPENEVEREST_URL": raw, "POD_NAMESPACE": "ns"}))
		if assert.Error(t, err, raw) {
			assert.Contains(t, err.Error(), "openeverest.url")
		}
	}
}

func TestURLHint(t *testing.T) {
	def, err := locateCore(envOf(map[string]string{"POD_NAMESPACE": "openeverest-system"}))
	require.NoError(t, err)
	assert.Contains(t, def.urlHint(), "the default for OpenEverest in namespace openeverest-system (from POD_NAMESPACE)")
	assert.Contains(t, def.urlHint(), "openeverest.url")

	set, err := locateCore(envOf(map[string]string{"OPENEVEREST_URL": "http://core:8080", "POD_NAMESPACE": "ns"}))
	require.NoError(t, err)
	assert.Contains(t, set.urlHint(), "http://core:8080 (from OPENEVEREST_URL)")
}

func TestUserToken(t *testing.T) {
	tests := map[string]struct {
		headers map[string]string
		want    string
	}{
		"delegated user token from core's plugin proxy": {
			headers: map[string]string{"OpenEverest-Delegated-Token": "delegated"},
			want:    "delegated",
		},
		"the delegated token wins": {
			headers: map[string]string{"OpenEverest-Delegated-Token": "delegated", "Authorization": "Bearer direct"},
			want:    "delegated",
		},
		"a direct request's bearer token": {
			headers: map[string]string{"Authorization": "Bearer direct"},
			want:    "direct",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/dashboard", nil)
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}
			got, err := userToken(r)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := userToken(httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	var status *statusError
	require.ErrorAs(t, err, &status)
	assert.Equal(t, http.StatusUnauthorized, status.status)
}

func TestTheDelegatedTokenReachesTheAPI(t *testing.T) {
	srv := newTestServer(t, &fakeSource{typ: "prometheus", status: source.Status{Enabled: true}})
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/dashboard"+instanceQuery, nil)
	require.NoError(t, err)
	req.Header.Set("OpenEverest-Delegated-Token", "allowed")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the backend calls the API with the delegated token")
}
