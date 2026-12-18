package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNetworkTopologyIsReadyAdminGetOnly(t *testing.T) {
	t.Parallel()

	const adminPath = "/api/admin/network/v1/topology"
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Settings: fakeSettings{}})
	for _, test := range []struct {
		name   string
		method string
		path   string
		token  string
		status int
	}{
		{"anonymous", http.MethodGet, adminPath, "", http.StatusUnauthorized},
		{"RCNet agent", http.MethodGet, adminPath, "scoped-token", http.StatusUnauthorized},
		{"user", http.MethodGet, adminPath, "user", http.StatusForbidden},
		{"bootstrap admin", http.MethodGet, adminPath, "bootstrap-admin", http.StatusForbidden},
		{"admin public path", http.MethodGet, "/api/network/v1/topology", "ready-admin", http.StatusUnauthorized},
		{"admin POST", http.MethodPost, adminPath, "ready-admin", http.StatusMethodNotAllowed},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, nil)
			if test.token != "" {
				request.Header.Set("Authorization", "Bearer "+test.token)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
		})
	}

	request := httptest.NewRequest(http.MethodGet, adminPath, nil)
	request.Header.Set("Authorization", "Bearer ready-admin")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	// The fixed path can be present on a machine that runs the monitor.
	if (response.Code != http.StatusOK && response.Code != http.StatusServiceUnavailable) ||
		response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ready admin response = %d, cache=%q", response.Code, response.Header().Get("Cache-Control"))
	}
}

func TestNetworkTopologyServesAtomicFileAndProjectsDisplayFields(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "topology.json")
	handler := networkTopologyHandler(path, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/admin/network/v1/topology?path=ignored", strings.NewReader("ignored"))

	get := func(wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != wantStatus || response.Header().Get("Cache-Control") != "no-store" ||
			response.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("response = %d, headers=%v, body=%s", response.Code, response.Header(), response.Body.String())
		}
		return response
	}
	unavailable := get(http.StatusServiceUnavailable)
	if strings.TrimSpace(unavailable.Body.String()) != `{"error":"Network topology is unavailable"}` {
		t.Fatalf("unexpected error body: %s", unavailable.Body)
	}

	now := time.Now().UTC().Truncate(time.Second)
	fixture := networkTopologyFixture(now, now)
	staging := filepath.Join(dir, "next.json")
	writeTopologyFixture(t, staging, fixture)
	if err := os.Rename(staging, path); err != nil {
		t.Fatal(err)
	}
	response := get(http.StatusOK)
	if strings.Contains(response.Body.String(), "private-fixture") {
		t.Fatalf("undeclared diagnostic fields returned: %s", response.Body)
	}
	var snapshot networkTopologySnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.GeneratedAt != now.Format(time.RFC3339) || len(snapshot.Links) != 2 || snapshot.Links[0].State != "ok" ||
		snapshot.Links[1].State != "unknown" || snapshot.Links[1].ObservedAt != nil || len(snapshot.Links[0].History) != 1 {
		t.Fatalf("unexpected topology: %#v", snapshot)
	}

	writeTopologyFixture(t, staging, strings.Replace(fixture, `"state":"ok"`, `"state":"degraded"`, 1))
	if err := os.Rename(staging, path); err != nil {
		t.Fatal(err)
	}
	if body := get(http.StatusOK).Body.String(); !strings.Contains(body, `"state":"degraded"`) {
		t.Fatalf("new snapshot missing: %s", body)
	}
}

func TestNetworkTopologyStaleKeepsMeasurementsAndTimestamps(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name       string
		generated  time.Time
		observed   time.Time
		firstState string
	}{
		{"fresh", now, now, "ok"},
		{"exact threshold", now.Add(-90 * time.Second), now.Add(-90 * time.Second), "ok"},
		{"old snapshot", now.Add(-91 * time.Second), now.Add(-89 * time.Second), "stale"},
		{"old link in fresh snapshot", now, now.Add(-91 * time.Second), "stale"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "topology.json")
			writeTopologyFixture(t, path, networkTopologyFixture(test.generated, test.observed))
			snapshot, ok := readNetworkTopology(path, now)
			if !ok {
				t.Fatal("snapshot rejected")
			}
			observed := test.observed.Format(time.RFC3339)
			measured := snapshot.Links[0]
			unmeasured := snapshot.Links[1]
			if snapshot.GeneratedAt != test.generated.Format(time.RFC3339) || snapshot.ObservedAt == nil || *snapshot.ObservedAt != observed ||
				measured.State != test.firstState || measured.ObservedAt == nil || *measured.ObservedAt != observed ||
				measured.RTTMS == nil || *measured.RTTMS != 24.5 || measured.Sent == nil || *measured.Sent != 3 ||
				measured.Received == nil || *measured.Received != 3 ||
				len(measured.History) != 1 || measured.History[0].At != observed ||
				unmeasured.State != "unknown" || unmeasured.ObservedAt != nil {
				t.Fatalf("unexpected topology: %#v", snapshot)
			}
		})
	}
}

func TestNetworkTopologyPlanHealthKeepsItsOwnFreshnessWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name        string
		snapshotAge time.Duration
		linkAge     time.Duration
		planState   string
	}{
		{"regular Plan interval", 0, 180 * time.Second, "ok"},
		{"exact Plan threshold", 0, 240 * time.Second, "ok"},
		{"older than Plan threshold", 0, 241 * time.Second, "stale"},
		{"old snapshot overrides Plan interval", 91 * time.Second, 180 * time.Second, "stale"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := networkTopologyFixture(now.Add(-test.snapshotAge), now.Add(-test.linkAge))
			var snapshot networkTopologySnapshot
			if err := json.Unmarshal([]byte(fixture), &snapshot); err != nil {
				t.Fatal(err)
			}
			plan := snapshot.Links[0]
			plan.ID = "plan-link-plan-health"
			snapshot.Links = append(snapshot.Links, plan)
			if !snapshot.validateAndMarkStale(now) {
				t.Fatal("snapshot rejected")
			}
			if normal, special := snapshot.Links[0].State, snapshot.Links[2].State; normal != "stale" || special != test.planState {
				t.Fatalf("states = %s, %s, want stale, %s", normal, special, test.planState)
			}
		})
	}
}

func TestNetworkTopologyRejectsInvalidSource(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	fixture := networkTopologyFixture(now, now)
	for _, test := range []struct {
		name string
		data string
	}{
		{"malformed", `{"details":"private-fixture"`},
		{"trailing JSON", fixture + "{}"},
		{"too large", fixture + strings.Repeat(" ", maxNetworkTopologyBytes-len(fixture)+1)},
		{"wrong interval", strings.Replace(fixture, `"interval_seconds":30`, `"interval_seconds":10`, 1)},
		{"non-UTC timestamp", strings.Replace(fixture, `Z"`, `+03:00"`, 1)},
		{"dangling route", strings.Replace(fixture, `"steps":["client","edge","server"]`, `"steps":["missing"]`, 1)},
		{"invalid loss", strings.Replace(fixture, `"loss_pct":0`, `"loss_pct":150`, 1)},
		{"invalid packet count", strings.Replace(fixture, `"received":3`, `"received":4`, 1)},
		{"missing packet count", strings.Replace(fixture, `"received":3,`, "", 1)},
		{"invalid status", strings.Replace(fixture, `"state":"ok"`, `"state":"healthy"`, 1)},
		{"unobserved healthy status", strings.Replace(fixture, `"state":"unknown"`, `"state":"ok"`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "topology.json")
			writeTopologyFixture(t, path, test.data)
			handler := networkTopologyHandler(path, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			if response.Code != http.StatusServiceUnavailable || response.Header().Get("Cache-Control") != "no-store" ||
				strings.TrimSpace(response.Body.String()) != `{"error":"Network topology is unavailable"}` {
				t.Fatalf("unexpected response = %d, %s", response.Code, response.Body)
			}
		})
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "topology.json")
	writeTopologyFixture(t, path, fixture+strings.Repeat(" ", maxNetworkTopologyBytes-len(fixture)))
	if _, ok := readNetworkTopology(path, now); !ok {
		t.Fatal("file at the size limit rejected")
	}
	symlink := filepath.Join(dir, "symlink")
	if err := os.Symlink(path, symlink); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, nonFile := range []string{dir, symlink, fifo} {
		if _, ok := readNetworkTopology(nonFile, now); ok {
			t.Fatalf("non-regular source accepted: %s", nonFile)
		}
	}
}

func writeTopologyFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func networkTopologyFixture(generated, observed time.Time) string {
	return fmt.Sprintf(`{
		"generated_at": %q, "observed_at": %[2]q, "interval_seconds":30, "window_seconds":900,
		"diagnostics":{"token":"private-fixture"},
		"nodes":[
			{"id":"client","label":"Клиент","host":"Utils","kind":"client","detail":"Внешняя проверка"},
			{"id":"edge","label":"HAProxy","host":"Яндекс","kind":"edge","detail":"Точка входа"},
			{"id":"server","label":"Игровой сервер","host":"Gercena","kind":"server","detail":"Игровой мир"}
		],
		"routes":[{"id":"game","label":"Игровой маршрут","detail":"Подключение","steps":["client","edge","server"]}],
		"links":[
			{"id":"measured","from":"client","to":"edge","detail":"Вход","probe":"Замер ICMP","state":"ok",
			 "observed_at": %[2]q, "rtt_ms":24.5,"loss_pct":0,"sent":3,"received":3,
			 "history":[{"at": %[2]q, "rtt_ms":24.5,"loss_pct":0,"raw":"private-fixture"}]},
			{"id":"unmeasured","from":"edge","to":"server","detail":"Маршрут","probe":"Без пробы","state":"unknown",
			 "observed_at":null,"rtt_ms":null,"loss_pct":null,"sent":0,"received":0,"history":[]}
		]
	}`, generated.Format(time.RFC3339), observed.Format(time.RFC3339))
}
