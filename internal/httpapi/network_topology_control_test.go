package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNetworkTopologyControlReadsOnlyGatewayNodes(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	lastSeen := now.Add(-135 * time.Second).Format(time.RFC3339Nano)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Method != http.MethodGet || request.URL.Path != "/pinned/v1/nodes" ||
			request.URL.RawQuery != "" || request.ContentLength != 0 ||
			request.Header.Get("Authorization") != "Bearer fake-service-token" || request.Header.Get("Accept") != "application/json" ||
			request.Header.Get("Cookie") != "" || request.Header.Get("X-RCNet-Actor-ID") != "" {
			t.Error("unexpected gateway request")
		}
		fmt.Fprintf(response, `{"nodes":[
			{"id":"gercena-root","disabled":false,"last_seen":%q},
			{"id":"gercena","disabled":false,"last_seen":%q,"diagnostics":{"token":"private-fixture"}}
		]}`, now.Format(time.RFC3339Nano), lastSeen)
	}))
	defer server.Close()
	proxy, err := NewNetworkProxy(NetworkProxyConfig{BaseURL: server.URL + "/pinned", Token: "fake-service-token"})
	if err != nil {
		t.Fatal(err)
	}
	path, original := writeControlTopologyFixture(t, now)
	handler := networkTopologyHandler(path, proxy)
	request := httptest.NewRequest(http.MethodGet, "/api/admin/network/v1/topology?node=gercena-root", strings.NewReader("ignored"))
	request.Header.Set("Authorization", "Bearer caller-token")
	request.Header.Set("Accept", "text/plain")
	request.Header.Set("Cookie", "session=ignored")
	request.Header.Set("X-RCNet-Actor-ID", "ignored")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	got := decodeControlTopology(t, response)
	if requests.Load() != 1 || strings.Contains(response.Body.String(), "private-fixture") {
		t.Fatalf("unexpected gateway requests or response leak")
	}
	if got.GeneratedAt != original.GeneratedAt || !reflect.DeepEqual(got.ObservedAt, original.ObservedAt) ||
		!reflect.DeepEqual(got.Nodes, original.Nodes) || !reflect.DeepEqual(got.Routes, original.Routes) ||
		!reflect.DeepEqual(got.Links[:2], original.Links[:2]) {
		t.Fatal("control probe changed the monitor snapshot")
	}

	gateway, agent := got.Links[2], got.Links[3]
	if gateway.State != "ok" || gateway.RTTMS == nil || *gateway.RTTMS < 0 ||
		agent.State != "down" || agent.RTTMS != nil || !strings.Contains(agent.Detail, "Последний контакт был ") {
		t.Fatalf("gateway and agent status = %s, %s", gateway.State, agent.State)
	}
	for _, link := range []networkTopologyLink{gateway, agent} {
		if link.ObservedAt == nil || *link.ObservedAt == lastSeen ||
			link.Sent == nil || *link.Sent != 0 || link.Received == nil || *link.Received != 0 ||
			link.LossPct != nil || link.History == nil || len(link.History) != 0 {
			t.Fatalf("incorrect control observation: %#v", link)
		}
		stamp, err := time.Parse(time.RFC3339Nano, *link.ObservedAt)
		if err != nil || stamp.Before(now) || stamp.After(time.Now()) {
			t.Fatalf("observation is not the time of the gateway check: %q", *link.ObservedAt)
		}
	}
}

func TestNetworkTopologyControlHandlesUnavailableGateway(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		status      int
		body        string
		gateway     string
		agentDetail string
	}{
		{"unconfigured", 0, "", "unknown", "Сведения об агенте недоступны."},
		{"denied", http.StatusUnauthorized, `{"error":"private-fixture"}`, "down", "Сведения об агенте недоступны."},
		{"redirect", http.StatusFound, "", "down", "Сведения об агенте недоступны."},
		{"invalid list", http.StatusOK, `{"nodes":null}`, "down", "Сведения об агенте недоступны."},
		{"invalid entry", http.StatusOK, `{"nodes":[null]}`, "down", "Сведения об агенте недоступны."},
		{"oversized", http.StatusOK, `{"nodes":[]}` + strings.Repeat(" ", maxTopologyNodesBytes), "down", "Сведения об агенте недоступны."},
		{"missing agent", http.StatusOK, `{"nodes":[]}`, "ok", "В списке узлов нет агента Gercena."},
	} {
		t.Run(test.name, func(t *testing.T) {
			var proxy *NetworkProxy
			if test.status != 0 {
				server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
					if request.URL.Path != networkNodesPath {
						t.Error("gateway request left the read-only path")
					}
					if test.status == http.StatusFound {
						response.Header().Set("Location", "/v1/jobs")
					}
					response.WriteHeader(test.status)
					fmt.Fprint(response, test.body)
				}))
				defer server.Close()
				var err error
				proxy, err = NewNetworkProxy(NetworkProxyConfig{BaseURL: server.URL, Token: "fake-service-token"})
				if err != nil {
					t.Fatal(err)
				}
			}
			path, _ := writeControlTopologyFixture(t, time.Now())
			response := httptest.NewRecorder()
			networkTopologyHandler(path, proxy).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			got := decodeControlTopology(t, response)
			gateway, agent := got.Links[2], got.Links[3]
			if gateway.State != test.gateway || (gateway.ObservedAt != nil) != (test.status != 0) ||
				agent.State != "unknown" || (agent.ObservedAt != nil) != (test.gateway == "ok") ||
				!strings.Contains(agent.Detail, test.agentDetail) || strings.Contains(response.Body.String(), "private-fixture") {
				t.Fatalf("unexpected fallback: gateway=%#v, agent=%#v", gateway, agent)
			}
		})
	}
}

func TestNetworkTopologyControlDoesNotWaitForSlowGatewayBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		fmt.Fprint(response, `{"nodes":`)
		response.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	defer server.Close()
	proxy, err := NewNetworkProxy(NetworkProxyConfig{BaseURL: server.URL, Token: "fake-service-token"})
	if err != nil {
		t.Fatal(err)
	}
	path, _ := writeControlTopologyFixture(t, time.Now())
	response := httptest.NewRecorder()
	started := time.Now()
	networkTopologyHandler(path, proxy).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	elapsed := time.Since(started)
	got := decodeControlTopology(t, response)
	if elapsed > 2*topologyNodesTimeout || got.Links[2].State != "down" || got.Links[3].State != "unknown" {
		t.Fatalf("slow gateway outcome: %s in %s", got.Links[2].State, elapsed)
	}
}

func TestNetworkTopologyControlSkipsGatewayOnStaleSnapshot(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		t.Error("old snapshot triggered a gateway probe")
		response.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	proxy, err := NewNetworkProxy(NetworkProxyConfig{BaseURL: server.URL, Token: "fake-service-token"})
	if err != nil {
		t.Fatal(err)
	}
	path, _ := writeControlTopologyFixture(t, time.Now().Add(-91*time.Second))
	response := httptest.NewRecorder()
	networkTopologyHandler(path, proxy).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	got := decodeControlTopology(t, response)
	if got.Links[0].State != "stale" || got.Links[2].State != "unknown" || got.Links[3].State != "unknown" {
		t.Fatalf("old snapshot states = %s, %s, %s", got.Links[0].State, got.Links[2].State, got.Links[3].State)
	}
}

func TestNetworkTopologyGercenaHeartbeatStates(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	enabled, disabled := false, true
	for _, test := range []struct {
		name     string
		lastSeen string
		disabled *bool
		state    string
	}{
		{"exact fresh threshold", now.Add(-45 * time.Second).Format(time.RFC3339Nano), &enabled, "ok"},
		{"stale", now.Add(-45*time.Second - time.Nanosecond).Format(time.RFC3339Nano), &enabled, "stale"},
		{"exact down threshold", now.Add(-2 * time.Minute).Format(time.RFC3339Nano), &enabled, "stale"},
		{"down", now.Add(-2*time.Minute - time.Nanosecond).Format(time.RFC3339Nano), &enabled, "down"},
		{"missing", "", &enabled, "unknown"},
		{"zero", "0001-01-01T00:00:00Z", &enabled, "unknown"},
		{"future", now.Add(time.Second).Format(time.RFC3339Nano), &enabled, "unknown"},
		{"disabled with fresh heartbeat", now.Format(time.RFC3339Nano), &disabled, "down"},
		{"disabled without heartbeat", "", &disabled, "down"},
		{"absent disabled field", now.Format(time.RFC3339Nano), nil, "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := topologyGatewayNode{ID: "gercena", LastSeen: test.lastSeen, Disabled: test.disabled}
			if got, _ := topologyGercenaState([]topologyGatewayNode{node}, now); got != test.state {
				t.Fatalf("state = %q, want %q", got, test.state)
			}
		})
	}
}

func writeControlTopologyFixture(t *testing.T, now time.Time) (string, networkTopologySnapshot) {
	t.Helper()
	now = now.UTC().Truncate(time.Second)
	var snapshot networkTopologySnapshot
	if err := json.Unmarshal([]byte(networkTopologyFixture(now, now)), &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api", "gateway", "agent"} {
		snapshot.Nodes = append(snapshot.Nodes, networkTopologyNode{ID: id, Host: "Test", Label: id, Kind: "service"})
	}
	zero := 0
	for _, endpoints := range [][2]string{{"api", "gateway"}, {"gateway", "agent"}} {
		from, to := endpoints[0], endpoints[1]
		snapshot.Links = append(snapshot.Links, networkTopologyLink{
			ID: from + "-" + to, From: from, To: to, State: "unknown", Probe: "RCNet", Detail: "Описание.",
			Sent: &zero, Received: &zero, History: []networkTopologySample{},
		})
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "topology.json")
	writeTopologyFixture(t, path, string(data))
	return path, snapshot
}

func decodeControlTopology(t *testing.T, response *httptest.ResponseRecorder) networkTopologySnapshot {
	t.Helper()
	var snapshot networkTopologySnapshot
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected topology response: %d %s", response.Code, response.Body)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil || len(snapshot.Links) != 4 {
		t.Fatalf("unexpected topology response: %v, %s", err, response.Body)
	}
	return snapshot
}
