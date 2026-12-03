package wireguard

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/workout"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReissuePeerCredentialsRotatesKeysAtomically(t *testing.T) {
	t.Run("default WireGuard", func(t *testing.T) {
		testReissuePeerCredentials(t, CreateRelayRequest{
			PublicEndpoint: "203.0.113.10:51820", ClientCIDR: "10.89.0.0/29", ClientDNS: "1.1.1.1",
		}, ProtocolWireGuard, "wg-users", "10.89.0.2")
	})
	t.Run("AmneziaWG", func(t *testing.T) {
		testReissuePeerCredentials(t, CreateRelayRequest{
			PublicEndpoint: "203.0.113.10:51821", ClientCIDR: "10.90.0.128/25", ClientDNS: "10.90.0.1",
			Protocol: ProtocolAmneziaWG, AmneziaParameters: amneziaTestParameters(),
		}, ProtocolAmneziaWG, "awg-users", "10.90.0.130")
	})
}

func testReissuePeerCredentials(t *testing.T, request CreateRelayRequest, protocol, interfaceName, assignedIP string) {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	key := make([]byte, 32)
	for index := range key {
		key[index] = byte(index + 1)
	}
	cipher, err := NewCredentialsCipher(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(pool, cipher)
	now := time.Date(2026, time.August, 30, 12, 0, 0, 0, time.UTC)
	service.clock = func() time.Time { return now }
	request.Name = fmt.Sprintf("Reissue relay %d", time.Now().UnixNano())
	relay, err := service.CreateRelay(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_peers WHERE relay_id=$1::uuid`, relay.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_relays WHERE id=$1::uuid`, relay.ID)
	})
	if relay.Protocol != protocol || relay.InterfaceName != interfaceName {
		t.Fatalf("created relay protocol = %q, interface = %q", relay.Protocol, relay.InterfaceName)
	}
	serverKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := service.Heartbeat(ctx, relay.ID, Heartbeat{ServerPublicKey: serverKey, PublicEndpoint: relay.PublicEndpoint, AppliedRevision: 0}); err != nil {
		t.Fatal(err)
	}
	original, err := service.CreatePeer(ctx, relay.ID, CreatePeerRequest{Name: "Phone"})
	if err != nil {
		t.Fatal(err)
	}
	interfaceConfig, peerConfig, foundPeer := strings.Cut(original.ClientConfig, "\n[Peer]\n")
	if !foundPeer || original.Peer.AssignedIP != assignedIP || original.FileName != "phone.conf" ||
		!strings.Contains(interfaceConfig, "\nDNS = "+request.ClientDNS+"\nMTU = 1280\n") ||
		!strings.Contains(interfaceConfig, "\nAddress = "+assignedIP+"/32\n") ||
		!strings.Contains(peerConfig, "\nEndpoint = "+request.PublicEndpoint+"\nAllowedIPs = 0.0.0.0/0\n") ||
		strings.Contains(peerConfig, "PresharedKey") {
		t.Fatal("issued profile has unexpected network settings")
	}
	if protocol == ProtocolAmneziaWG {
		for name, value := range request.AmneziaParameters {
			if !strings.Contains(interfaceConfig, "\n"+name+" = "+value+"\n") {
				t.Errorf("issued AmneziaWG profile is missing %s in [Interface]", name)
			}
		}
		_, err := service.UpdateExitPreference(ctx, relay.ID, UpdateExitPreferenceRequest{Preference: "AUTO"})
		var domainError *workout.Error
		if !errors.As(err, &domainError) || domainError.Status != http.StatusConflict {
			t.Fatalf("AmneziaWG exit preference returned %v, want HTTP 409", err)
		}
	} else if strings.Contains(interfaceConfig, "\nJc = ") {
		t.Fatal("default WireGuard profile includes AmneziaWG parameters")
	}
	before, err := service.ListRelays(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeRelay, beforeFound := relayByID(before, relay.ID)
	if !beforeFound || beforeRelay.Protocol != protocol {
		t.Fatalf("listed relay protocol = %q", beforeRelay.Protocol)
	}
	listed, err := json.Marshal(beforeRelay)
	if err != nil || !strings.Contains(string(listed), `"protocol":"`+protocol+`"`) || strings.Contains(string(listed), `"amneziaParameters"`) {
		t.Fatal("relay JSON must expose protocol only")
	}
	persisted, err := service.Credentials(ctx, relay.ID, original.Peer.ID)
	if err != nil || persisted.ClientConfig != original.ClientConfig {
		t.Fatalf("issued profile did not round-trip: %v", err)
	}
	reissued, err := service.ReissuePeerCredentials(ctx, relay.ID, original.Peer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reissued.Peer.ID != original.Peer.ID || reissued.Peer.AssignedIP != original.Peer.AssignedIP || reissued.Peer.PublicKey == original.Peer.PublicKey || reissued.ClientConfig == original.ClientConfig {
		t.Fatal("reissue did not preserve peer identity and rotate its key")
	}
	_, originalNetwork, _ := strings.Cut(original.ClientConfig, "\nAddress = ")
	_, reissuedNetwork, _ := strings.Cut(reissued.ClientConfig, "\nAddress = ")
	if originalNetwork != reissuedNetwork {
		t.Fatal("reissue changed profile network settings")
	}
	after, err := service.ListRelays(ctx)
	if err != nil {
		t.Fatal(err)
	}
	afterRelay, afterFound := relayByID(after, relay.ID)
	if !afterFound || afterRelay.DesiredRevision != beforeRelay.DesiredRevision+1 {
		t.Fatalf("desired revision before=%#v after=%#v", before, after)
	}
	persisted, err = service.Credentials(ctx, relay.ID, original.Peer.ID)
	if err != nil || persisted.ClientConfig != reissued.ClientConfig {
		t.Fatalf("reissued profile did not round-trip: %v", err)
	}
	if err := service.SetPeerIDsEnabled(ctx, relay.ID, []string{original.Peer.ID}, false); err != nil {
		t.Fatal(err)
	}
	desired, err := service.Desired(ctx, relay.ID)
	if err != nil || len(desired.Peers) != 0 {
		t.Fatalf("blocked peer leaked into desired state: %#v error=%v", desired, err)
	}
	if err := service.SetPeerIDsEnabled(ctx, relay.ID, []string{original.Peer.ID}, true); err != nil {
		t.Fatal(err)
	}
	desired, err = service.Desired(ctx, relay.ID)
	if err != nil || desired.InterfaceName != interfaceName || len(desired.Peers) != 1 ||
		desired.Peers[0].PublicKey != reissued.Peer.PublicKey || desired.Peers[0].AllowedIP != assignedIP+"/32" {
		t.Fatalf("reapproved peer missing from desired state: %#v error=%v", desired, err)
	}
}

func relayByID(relays []Relay, relayID string) (Relay, bool) {
	for _, relay := range relays {
		if relay.ID == relayID {
			return relay, true
		}
	}
	return Relay{}, false
}
