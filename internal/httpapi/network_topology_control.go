package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	topologyNodesTimeout  = time.Second
	maxTopologyNodesBytes = 256 << 10
)

type topologyGatewayNode struct {
	ID       string `json:"id"`
	LastSeen string `json:"last_seen"`
	Disabled *bool  `json:"disabled"`
}

func enrichTopologyControl(ctx context.Context, snapshot *networkTopologySnapshot, proxy *NetworkProxy) {
	var gateway, agent *networkTopologyLink
	for index := range snapshot.Links {
		link := &snapshot.Links[index]
		switch {
		case link.ID == "api-gateway" && link.From == "api" && link.To == "gateway":
			gateway = link
		case link.ID == "gateway-agent" && link.From == "gateway" && link.To == "agent":
			agent = link
		}
	}
	if gateway == nil && agent == nil {
		return
	}
	if proxy == nil {
		setTopologyControlObservation(gateway, "unknown", nil, nil, "Доступ к шлюзу не настроен.")
		setTopologyControlObservation(agent, "unknown", nil, nil, "Сведения об агенте недоступны.")
		return
	}

	started := time.Now()
	nodes, ok := proxy.topologyNodes(ctx)
	checkedAt := time.Now()
	observedAt := checkedAt.UTC().Format(time.RFC3339Nano)
	if !ok {
		setTopologyControlObservation(gateway, "down", &observedAt, nil, "Шлюз не вернул список узлов.")
		setTopologyControlObservation(agent, "unknown", nil, nil, "Сведения об агенте недоступны.")
		return
	}

	rttMS := float64(checkedAt.Sub(started)) / float64(time.Millisecond)
	setTopologyControlObservation(gateway, "ok", &observedAt, &rttMS, "")
	state, detail := topologyGercenaState(nodes, checkedAt)
	setTopologyControlObservation(agent, state, &observedAt, nil, detail)
}

func (p *NetworkProxy) topologyNodes(ctx context.Context) ([]topologyGatewayNode, bool) {
	ctx, cancel := context.WithTimeout(ctx, min(p.timeout, topologyNodesTimeout))
	defer cancel()
	target := p.upstreamURL(networkNodesPath)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, false
	}
	request.Header.Set("Authorization", bearerValue(p.token))
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Cache-Control", "no-cache")

	response, err := p.client.Do(request)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, false
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxTopologyNodesBytes+1))
	if err != nil || len(body) > maxTopologyNodesBytes {
		return nil, false
	}
	var result struct {
		Nodes []topologyGatewayNode `json:"nodes"`
	}
	if json.Unmarshal(body, &result) != nil || result.Nodes == nil || ctx.Err() != nil {
		return nil, false
	}
	for _, node := range result.Nodes {
		if node.ID == "" {
			return nil, false
		}
	}
	return result.Nodes, true
}

func topologyGercenaState(nodes []topologyGatewayNode, now time.Time) (state, detail string) {
	for _, node := range nodes {
		if node.ID != "gercena" {
			continue
		}
		if node.Disabled == nil {
			return "unknown", "Шлюз не сообщил состояние агента Gercena."
		}
		seen, err := time.Parse(time.RFC3339Nano, node.LastSeen)
		if err != nil || seen.IsZero() || seen.After(now) {
			if *node.Disabled {
				return "down", "Агент отключён в RCNet."
			}
			return "unknown", "Шлюз не сообщил время последнего контакта агента Gercena."
		}
		age := now.Sub(seen)
		detail := topologyLastContact(age)
		// Match the existing RCNet doctor heartbeat thresholds.
		switch {
		case *node.Disabled:
			return "down", "Агент отключён в RCNet. " + detail
		case age > 2*time.Minute:
			return "down", detail
		case age > 45*time.Second:
			return "stale", detail
		default:
			return "ok", detail
		}
	}
	return "unknown", "В списке узлов нет агента Gercena."
}

func topologyLastContact(age time.Duration) string {
	switch {
	case age >= 24*time.Hour:
		return fmt.Sprintf("Последний контакт был %d дн. назад.", age/(24*time.Hour))
	case age >= time.Hour:
		return fmt.Sprintf("Последний контакт был %d ч назад.", age/time.Hour)
	default:
		return fmt.Sprintf("Последний контакт был %d с назад.", age/time.Second)
	}
}

func setTopologyControlObservation(link *networkTopologyLink, state string, observedAt *string, rttMS *float64, detail string) {
	if link == nil {
		return
	}
	zero := 0
	link.State = state
	link.ObservedAt = observedAt
	link.RTTMS = rttMS
	link.LossPct = nil
	link.Sent = &zero
	link.Received = &zero
	link.History = []networkTopologySample{}
	if detail != "" {
		link.Detail = strings.TrimSpace(link.Detail + " " + detail)
	}
}
