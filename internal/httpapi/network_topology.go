package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	networkTopologyPath            = "/run/rcnet-topology/topology.json"
	maxNetworkTopologyBytes        = 256 << 10
	networkTopologyIntervalSeconds = 30
	networkTopologyWindowSeconds   = 900
	networkTopologyStaleAfter      = 3 * networkTopologyIntervalSeconds * time.Second
	networkTopologyPlanStaleAfter  = 240 * time.Second
)

type networkTopologySnapshot struct {
	GeneratedAt     string                 `json:"generated_at"`
	ObservedAt      *string                `json:"observed_at"`
	IntervalSeconds int                    `json:"interval_seconds"`
	WindowSeconds   int                    `json:"window_seconds"`
	Nodes           []networkTopologyNode  `json:"nodes"`
	Routes          []networkTopologyRoute `json:"routes"`
	Links           []networkTopologyLink  `json:"links"`
	sourceStale     bool
}

type networkTopologyNode struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Host   string `json:"host"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

type networkTopologyRoute struct {
	ID     string   `json:"id"`
	Label  string   `json:"label"`
	Detail string   `json:"detail"`
	Steps  []string `json:"steps"`
}

type networkTopologyLink struct {
	ID         string                  `json:"id"`
	From       string                  `json:"from"`
	To         string                  `json:"to"`
	Detail     string                  `json:"detail"`
	Probe      string                  `json:"probe"`
	State      string                  `json:"state"`
	ObservedAt *string                 `json:"observed_at"`
	RTTMS      *float64                `json:"rtt_ms"`
	LossPct    *float64                `json:"loss_pct"`
	Sent       *int                    `json:"sent"`
	Received   *int                    `json:"received"`
	History    []networkTopologySample `json:"history"`
}

type networkTopologySample struct {
	At      string   `json:"at"`
	RTTMS   *float64 `json:"rtt_ms"`
	LossPct *float64 `json:"loss_pct"`
}

func networkTopologyHandler(path string, proxy *NetworkProxy) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		noStore(response)
		snapshot, ok := readNetworkTopology(path, time.Now())
		if !ok {
			writeNetworkError(response, http.StatusServiceUnavailable, "Network topology is unavailable")
			return
		}
		if !snapshot.sourceStale {
			enrichTopologyControl(request.Context(), &snapshot, proxy)
		}
		writeJSON(response, http.StatusOK, snapshot)
	}
}

func readNetworkTopology(path string, now time.Time) (networkTopologySnapshot, bool) {
	var snapshot networkTopologySnapshot
	// The publisher replaces a regular file. Reject symlinks and avoid blocking
	// on open if the source is accidentally replaced with a FIFO.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return snapshot, false
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxNetworkTopologyBytes {
		return snapshot, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxNetworkTopologyBytes+1))
	if err != nil || len(data) > maxNetworkTopologyBytes || !utf8.Valid(data) {
		return snapshot, false
	}
	// Project the monitor file onto the admin response fields.
	if json.Unmarshal(data, &snapshot) != nil || !snapshot.validateAndMarkStale(now) {
		return snapshot, false
	}
	return snapshot, true
}

func (snapshot *networkTopologySnapshot) validateAndMarkStale(now time.Time) bool {
	if snapshot.IntervalSeconds != networkTopologyIntervalSeconds || snapshot.WindowSeconds != networkTopologyWindowSeconds ||
		len(snapshot.Nodes) == 0 || snapshot.Routes == nil || snapshot.Links == nil {
		return false
	}
	interval := networkTopologyIntervalSeconds * time.Second
	generated, ok := parseTopologyTime(&snapshot.GeneratedAt, now.Add(interval))
	if !ok {
		return false
	}
	latestObservation := generated.Add(interval)
	if _, ok := parseTopologyTime(snapshot.ObservedAt, latestObservation); !ok {
		return false
	}

	nodes := make(map[string]bool, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		if !claimTopologyID(nodes, node.ID) || !validTopologyLabel(node.Label) || !validTopologyLabel(node.Host) ||
			!validTopologyText(node.Detail, 1024) {
			return false
		}
		switch node.Kind {
		case "client", "edge", "proxy", "server", "service", "tunnel":
		default:
			return false
		}
	}

	routes := make(map[string]bool, len(snapshot.Routes))
	for _, route := range snapshot.Routes {
		if !claimTopologyID(routes, route.ID) || !validTopologyLabel(route.Label) ||
			!validTopologyText(route.Detail, 1024) || len(route.Steps) == 0 {
			return false
		}
		for _, step := range route.Steps {
			if !nodes[step] {
				return false
			}
		}
	}

	snapshot.sourceStale = generated.Before(now.Add(-networkTopologyStaleAfter))
	links := make(map[string]bool, len(snapshot.Links))
	for index := range snapshot.Links {
		link := &snapshot.Links[index]
		if !claimTopologyID(links, link.ID) || !nodes[link.From] || !nodes[link.To] {
			return false
		}
		observed, ok := parseTopologyTime(link.ObservedAt, latestObservation)
		if !ok || !link.valid(latestObservation) {
			return false
		}
		staleAfter := networkTopologyStaleAfter
		if link.ID == "plan-link-plan-health" {
			staleAfter = networkTopologyPlanStaleAfter
		}
		if !observed.IsZero() && (snapshot.sourceStale || now.Sub(observed) > staleAfter) {
			link.State = "stale"
		}
	}
	return true
}

func (link networkTopologyLink) valid(latestObservation time.Time) bool {
	switch link.State {
	case "unknown":
	case "ok", "degraded", "down", "stale":
		if link.ObservedAt == nil {
			return false
		}
	default:
		return false
	}
	if !validTopologyLabel(link.Probe) || !validTopologyText(link.Detail, 1024) ||
		link.Sent == nil || link.Received == nil || *link.Sent < 0 || *link.Received < 0 || *link.Received > *link.Sent ||
		!validTopologyMetrics(link.RTTMS, link.LossPct) ||
		link.History == nil || len(link.History) > networkTopologyWindowSeconds/networkTopologyIntervalSeconds+1 {
		return false
	}
	var previous time.Time
	for _, point := range link.History {
		at, ok := parseTopologyTime(&point.At, latestObservation)
		if !ok || at.Before(previous) || !validTopologyMetrics(point.RTTMS, point.LossPct) {
			return false
		}
		previous = at
	}
	return true
}

func parseTopologyTime(value *string, latest time.Time) (time.Time, bool) {
	if value == nil {
		return time.Time{}, true
	}
	parsed, err := time.Parse(time.RFC3339, *value)
	return parsed, err == nil && strings.HasSuffix(*value, "Z") && !parsed.IsZero() && !parsed.After(latest)
}

func claimTopologyID(ids map[string]bool, id string) bool {
	if strings.TrimSpace(id) == "" || !validTopologyText(id, 64) || ids[id] {
		return false
	}
	ids[id] = true
	return true
}

func validTopologyLabel(value string) bool {
	return strings.TrimSpace(value) != "" && validTopologyText(value, 256)
}

func validTopologyText(value string, maxBytes int) bool {
	return len(value) <= maxBytes && strings.IndexFunc(value, unicode.IsControl) < 0
}

func validTopologyMetrics(rttMS, lossPct *float64) bool {
	return (rttMS == nil || *rttMS >= 0) && (lossPct == nil || (*lossPct >= 0 && *lossPct <= 100))
}
