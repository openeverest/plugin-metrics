package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"
)

const everestRequestTimeout = 10 * time.Second

// statusError carries an HTTP status to return to the caller.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string { return e.message }

// instance is the subset of the Instance CR the plugin needs.
type instance struct {
	Spec struct {
		ProviderRef struct {
			Name string `json:"name"`
		} `json:"providerRef"`
		Monitoring struct {
			Destinations []struct {
				DestinationRef struct {
					Name string `json:"name"`
				} `json:"destinationRef"`
			} `json:"destinations"`
		} `json:"monitoring"`
	} `json:"spec"`
}

// monitoringDestinations returns the names of the MonitoringDestinations the
// instance sends monitoring data to.
func (in *instance) monitoringDestinations() []string {
	var names []string
	for _, destination := range in.Spec.Monitoring.Destinations {
		names = append(names, destination.DestinationRef.Name)
	}
	return names
}

type everestClient struct {
	baseURL string
	// hint says where the client looked for the API, and what to set, for
	// the log when the API is unreachable.
	hint string
	http *http.Client
}

func newEverestClient(core coreLocation) *everestClient {
	return &everestClient{baseURL: core.URL, hint: core.urlHint(), http: &http.Client{Timeout: everestRequestTimeout}}
}

// getInstance fetches the Instance as the calling user, which doubles as the
// authorization check: the OpenEverest API enforces the user's own RBAC,
// narrowed to the Plugin's delegated permissions.
func (c *everestClient) getInstance(ctx context.Context, token string, ref instanceRef) (*instance, error) {
	apiURL := fmt.Sprintf("%s/v1/clusters/%s/namespaces/%s/instances/%s",
		c.baseURL,
		url.PathEscape(ref.k8sCluster),
		url.PathEscape(ref.namespace),
		url.PathEscape(ref.name),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.http.Do(req)
	if err != nil {
		log.Printf("OpenEverest API unreachable: %v; %s", err, c.hint)
		return nil, &statusError{status: http.StatusBadGateway, message: "OpenEverest API unreachable"}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return nil, &statusError{status: resp.StatusCode, message: http.StatusText(resp.StatusCode)}
	default:
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, &statusError{status: http.StatusBadGateway, message: fmt.Sprintf("OpenEverest API returned %d", resp.StatusCode)}
	}

	var in instance
	if err := json.NewDecoder(resp.Body).Decode(&in); err != nil {
		return nil, &statusError{status: http.StatusBadGateway, message: "invalid instance response"}
	}
	return &in, nil
}
