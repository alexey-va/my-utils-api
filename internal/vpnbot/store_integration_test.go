package vpnbot

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/telegram"
	"github.com/alexey-va/my-utils-api/internal/wireguard"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBotCreatesAndRedownloadsBothProtocolProfiles(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	store := NewStore(pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM wireguard_vpn_bot_audit_events WHERE target_telegram_user_id=$1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID)
	})
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveUser(ctx, userID, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPeerLimit(ctx, userID, 7, 2); err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	cipher, err := wireguard.NewCredentialsCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	wg := wireguard.NewService(pool, cipher)
	host := fmt.Sprintf("dual-%d.example", userID)
	profiles := []wireguard.CreateRelayRequest{
		{Protocol: wireguard.ProtocolWireGuard, PublicEndpoint: host + ":51820", ClientCIDR: "10.89.0.0/29"},
		{Protocol: wireguard.ProtocolAmneziaWG, PublicEndpoint: host + ":51821", ClientCIDR: "10.90.0.0/29",
			AmneziaParameters: map[string]string{"Jc": "4", "Jmin": "40", "Jmax": "70", "S1": "24", "S2": "16", "S3": "8", "S4": "4", "H1": "101", "H2": "202", "H3": "303", "H4": "404"}},
	}
	var relays []wireguard.Relay
	for _, profile := range profiles {
		profile.Name, profile.ClientDNS = profile.Protocol+" "+host, "1.1.1.1"
		relay, err := wg.CreateRelay(ctx, profile)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM wireguard_peers WHERE relay_id=$1::uuid`, relay.ID)
			_, _ = pool.Exec(ctx, `DELETE FROM wireguard_relays WHERE id=$1::uuid`, relay.ID)
		})
		if err := wg.Heartbeat(ctx, relay.ID, wireguard.Heartbeat{ServerPublicKey: key, PublicEndpoint: relay.PublicEndpoint}); err != nil {
			t.Fatal(err)
		}
		relays = append(relays, relay.Relay)
	}
	bot := &fakeMessenger{}
	service := NewService(Config{RelayID: relays[0].ID}, store, wg, bot)
	press := func(action string) {
		t.Helper()
		if err := service.Dispatch(ctx, telegram.InboundMessage{ChatID: userID, UserID: userID, ChatType: "private", Username: "bob_vpn", Text: action, Callback: true}); err != nil {
			t.Fatal(err)
		}
	}
	var files []string
	for i, relay := range relays {
		protocol := protocolLabel(relay.Protocol)
		press("vpn:create")
		press(buttonCallback(t, bot.buttons[len(bot.buttons)-1], protocol))
		expectedName := []string{"bob_vpn_1_wg.conf", "bob_vpn_1_awg.conf"}[i]
		if bot.fileName != expectedName || !strings.Contains(bot.fileContent, "Endpoint = "+relay.PublicEndpoint+"\n") || !strings.Contains(bot.fileCaption, protocol) || !strings.Contains(bot.photoCaption, protocol) {
			t.Fatalf("profile for %s did not deliver this relay's .conf and QR", protocol)
		}
		if hasAWG := strings.Contains(bot.fileContent, "\nJc = 4\n"); hasAWG != (relay.Protocol == wireguard.ProtocolAmneziaWG) {
			t.Fatalf("wrong profile format for %s", protocol)
		}
		files = append(files, bot.fileContent)
	}
	press("vpn:create")
	if bot.documents != 2 || !strings.Contains(bot.messages[len(bot.messages)-1], "Достигнут лимит") {
		t.Fatal("mixed protocols must count toward one owner limit")
	}
	owners, err := store.OwnedPeers(ctx, userID)
	if err != nil || len(owners) != 2 {
		t.Fatalf("owners=%v error=%v", owners, err)
	}
	press("vpn:list")
	devices := bot.buttons[len(bot.buttons)-1]
	for i, owner := range owners {
		protocol := protocolLabel(relays[i].Protocol)
		if owner.RelayID != relays[i].ID || owner.Protocol != relays[i].Protocol || !strings.Contains(devices, protocol+":vpn:peer:"+owner.PeerID) {
			t.Fatalf("device missing its relay or protocol: owner=%v", owner)
		}
		press("vpn:peer:" + owner.PeerID)
		if !strings.Contains(bot.messages[len(bot.messages)-1], "Протокол: "+protocol) {
			t.Fatalf("device detail missing %s", protocol)
		}
		card := bot.buttons[len(bot.buttons)-1]
		press(buttonCallback(t, card, "Скачать .conf"))
		press(buttonCallback(t, card, "QR-код"))
		if bot.documents != 3+i || bot.photos != 3+i || bot.fileContent != files[i] || !strings.Contains(bot.fileCaption, protocol) || !strings.Contains(bot.photoCaption, protocol) {
			t.Fatalf("redownload did not return this device's original profile for %s", protocol)
		}
	}
	if _, err := store.SetPeerLimit(ctx, userID, 7, 3); err != nil {
		t.Fatal(err)
	}
	press(createRelayCallback(relays[0]))
	if bot.fileName != "bob_vpn_2_wg.conf" {
		t.Fatalf("second WireGuard profile file = %q", bot.fileName)
	}
	press("vpn:delete:" + owners[0].PeerID)
	press(createRelayCallback(relays[0]))
	if bot.fileName != "bob_vpn_3_wg.conf" {
		t.Fatalf("WireGuard profile file after removing the first = %q", bot.fileName)
	}
}

func TestStoreApprovalAndOwnershipIsolation(t *testing.T) {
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
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	identity := Identity{TelegramUserID: userID, ChatID: userID, Username: "vpn_test", DisplayName: "VPN Test"}
	user, notify, err := store.RequestAccess(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_audit_events WHERE actor_telegram_user_id=$1 OR target_telegram_user_id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID)
	})
	if !notify || user.Status != StatusPending || user.PeerLimit != 1 {
		t.Fatalf("initial request = %#v, notify=%v", user, notify)
	}
	if _, notify, err := store.RequestAccess(ctx, identity); err != nil || notify {
		t.Fatalf("repeated request notify=%v error=%v", notify, err)
	}
	user, err = store.ApproveUser(ctx, userID, 7)
	if err != nil || user.Status != StatusApproved || user.ApprovedBy == nil || *user.ApprovedBy != 7 {
		t.Fatalf("approved user=%#v error=%v", user, err)
	}
	if _, err := store.SetPeerLimit(ctx, userID, 7, 3); err != nil {
		t.Fatal(err)
	}

	var relayID, peerID string
	name := fmt.Sprintf("VPN bot store test %d", userID)
	if err := pool.QueryRow(ctx, `INSERT INTO wireguard_relays(id,name,public_endpoint,client_cidr,client_dns,interface_name,agent_token_hash,created_at,updated_at) VALUES(gen_random_uuid(),$1,'203.0.113.10:51820','10.89.0.0/29','1.1.1.1','wg-users','hash',now(),now()) RETURNING id::text`, name).Scan(&relayID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_peers WHERE relay_id=$1::uuid`, relayID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_relays WHERE id=$1::uuid`, relayID)
	})
	if err := pool.QueryRow(ctx, `INSERT INTO wireguard_peers(id,relay_id,name,public_key,private_key_ciphertext,private_key_nonce,assigned_ip,created_at,updated_at) VALUES(gen_random_uuid(),$1::uuid,'Phone',$2,'cipher','nonce','10.89.0.2',now(),now()) RETURNING id::text`, relayID, fmt.Sprintf("public-%d", userID)).Scan(&peerID); err != nil {
		t.Fatal(err)
	}
	if err := store.AddOwnership(ctx, userID, relayID, peerID, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPeerLimit(ctx, userID, 7, 1); err != nil {
		t.Fatal(err)
	}
	var secondPeerID string
	if err := pool.QueryRow(ctx, `INSERT INTO wireguard_peers(id,relay_id,name,public_key,private_key_ciphertext,private_key_nonce,assigned_ip,created_at,updated_at) VALUES(gen_random_uuid(),$1::uuid,'Tablet',$2,'cipher','nonce','10.89.0.3',now(),now()) RETURNING id::text`, relayID, fmt.Sprintf("public-second-%d", userID)).Scan(&secondPeerID); err != nil {
		t.Fatal(err)
	}
	if err := store.AddOwnership(ctx, userID, relayID, secondPeerID, false, false); !errors.Is(err, ErrPeerLimitReached) {
		t.Fatalf("second ownership error = %v, want ErrPeerLimitReached", err)
	}
	if err := store.AddOwnership(ctx, userID, relayID, secondPeerID, true, false); err != nil {
		t.Fatalf("unlimited ownership error = %v", err)
	}
	owned, err := store.Ownership(ctx, userID, peerID)
	if err != nil || owned.RelayID != relayID {
		t.Fatalf("ownership=%#v error=%v", owned, err)
	}
	if _, err := store.Ownership(ctx, userID+1, peerID); err == nil {
		t.Fatal("another Telegram user must not resolve the peer ownership")
	}
	if _, err := store.BlockUser(ctx, userID, 7); err != nil {
		t.Fatal(err)
	}
	if err := store.AddOwnership(ctx, userID, relayID, secondPeerID, true, false); !errors.Is(err, ErrAccessNotApproved) {
		t.Fatalf("blocked ownership error = %v, want ErrAccessNotApproved", err)
	}
	if user, err = store.ApproveUser(ctx, userID, 7); err != nil || user.Status != StatusApproved {
		t.Fatalf("reapproved user=%#v error=%v", user, err)
	}
	var disabledPeers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM wireguard_peers WHERE id=ANY($1::uuid[]) AND NOT enabled`, []string{peerID, secondPeerID}).Scan(&disabledPeers); err != nil {
		t.Fatal(err)
	}
	if disabledPeers != 0 {
		t.Fatalf("disabled owned peers after approval = %d", disabledPeers)
	}
	if user, err = store.RejectUser(ctx, userID, 7); err != nil || user.Status != StatusRejected {
		t.Fatalf("rejected user=%#v error=%v", user, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM wireguard_peers WHERE id=ANY($1::uuid[]) AND NOT enabled`, []string{peerID, secondPeerID}).Scan(&disabledPeers); err != nil {
		t.Fatal(err)
	}
	if disabledPeers != 2 {
		t.Fatalf("enabled owned peers after rejection; disabled=%d", disabledPeers)
	}
	if err := store.AddOwnership(ctx, userID, relayID, secondPeerID, true, false); !errors.Is(err, ErrAccessNotApproved) {
		t.Fatalf("rejected ownership error = %v, want ErrAccessNotApproved", err)
	}
	if user, err = store.ApproveUser(ctx, userID, 7); err != nil || user.Status != StatusApproved {
		t.Fatalf("approved after rejection user=%#v error=%v", user, err)
	}
	admin, err := store.EnsureAdmin(ctx, Identity{
		TelegramUserID: userID,
		ChatID:         userID,
		Username:       "vpn_admin",
		DisplayName:    "VPN Admin",
	})
	if err != nil || admin.Status != StatusApproved || admin.Username != "vpn_admin" {
		t.Fatalf("ensured admin=%#v error=%v", admin, err)
	}
	var requested, approved, limitChanged, tunnelCreated int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action='ACCESS_REQUESTED'),count(*) FILTER (WHERE action='ACCESS_APPROVED'),count(*) FILTER (WHERE action='PEER_LIMIT_CHANGED'),count(*) FILTER (WHERE action='TUNNEL_CREATED') FROM wireguard_vpn_bot_audit_events WHERE target_telegram_user_id=$1`, userID).Scan(&requested, &approved, &limitChanged, &tunnelCreated); err != nil {
		t.Fatal(err)
	}
	if requested != 1 || approved != 3 || limitChanged != 2 || tunnelCreated != 2 {
		t.Fatalf("audit counts requested=%d approved=%d limits=%d created=%d", requested, approved, limitChanged, tunnelCreated)
	}
}

func TestDeletePreviewUserRemovesOnlyTheIsolatedTestAccountAndAudit(t *testing.T) {
	t.Parallel()
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	adminID := time.Now().UnixNano() % maxPreviewAdminID
	if adminID <= 0 {
		adminID = 1
	}
	userID, err := previewUserID(adminID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: adminID, DisplayName: "Preview"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_audit_events WHERE actor_telegram_user_id=$1 OR target_telegram_user_id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID)
	})

	if err := store.DeletePreviewUser(ctx, userID, adminID+1); err == nil {
		t.Fatal("DeletePreviewUser() accepted another admin chat")
	}
	if err := store.DeletePreviewUser(ctx, userID, adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.User(ctx, userID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("preview user still exists: %v", err)
	}
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM wireguard_vpn_bot_audit_events WHERE actor_telegram_user_id=$1 OR target_telegram_user_id=$1`, userID).Scan(&auditCount); err != nil || auditCount != 0 {
		t.Fatalf("preview audit count=%d error=%v", auditCount, err)
	}
}

func TestBlockUserSerializesWithOwnershipAndRejectsTheLatePeer(t *testing.T) {
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	barrier := &blockRelayUpdateBarrier{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(barrier.unblock)
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 2
	config.ConnConfig.Tracer = barrier
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	identity := Identity{TelegramUserID: userID, ChatID: userID, Username: "vpn_block_race", DisplayName: "VPN Block Race"}
	if _, _, err := store.RequestAccess(ctx, identity); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID)
	})
	if _, err := store.ApproveUser(ctx, userID, 7); err != nil {
		t.Fatal(err)
	}

	var relayID, ownedPeerID, latePeerID string
	name := fmt.Sprintf("VPN bot block race %d", userID)
	if err := pool.QueryRow(ctx, `INSERT INTO wireguard_relays(id,name,public_endpoint,client_cidr,client_dns,interface_name,agent_token_hash,created_at,updated_at) VALUES(gen_random_uuid(),$1,'203.0.113.11:51820','10.90.0.0/29','1.1.1.1','wg-users','hash',now(),now()) RETURNING id::text`, name).Scan(&relayID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_peers WHERE relay_id=$1::uuid`, relayID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_relays WHERE id=$1::uuid`, relayID)
	})
	for index, target := range []*string{&ownedPeerID, &latePeerID} {
		if err := pool.QueryRow(ctx, `INSERT INTO wireguard_peers(id,relay_id,name,public_key,private_key_ciphertext,private_key_nonce,assigned_ip,created_at,updated_at) VALUES(gen_random_uuid(),$1::uuid,$2,$3,'cipher','nonce',$4,now(),now()) RETURNING id::text`, relayID, fmt.Sprintf("Peer %d", index), fmt.Sprintf("block-race-public-%d-%d", userID, index), fmt.Sprintf("10.90.0.%d", index+2)).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddOwnership(ctx, userID, relayID, ownedPeerID, false, false); err != nil {
		t.Fatal(err)
	}

	type blockResult struct {
		user User
		err  error
	}
	blockedResult := make(chan blockResult, 1)
	go func() {
		blocked, blockErr := store.BlockUser(ctx, userID, 7)
		blockedResult <- blockResult{user: blocked, err: blockErr}
	}()
	select {
	case <-barrier.entered:
	case result := <-blockedResult:
		t.Fatalf("BlockUser returned before the barrier: user=%#v error=%v", result.user, result.err)
	case <-time.After(3 * time.Second):
		t.Fatal("BlockUser did not reach the relay update barrier")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	err = store.AddOwnership(waitCtx, userID, relayID, latePeerID, false, false)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("concurrent ownership error = %v, want bounded row-lock cancellation", err)
	}
	barrier.unblock()
	var result blockResult
	select {
	case result = <-blockedResult:
	case <-time.After(3 * time.Second):
		t.Fatal("BlockUser did not finish after releasing the barrier")
	}
	if result.err != nil || result.user.Status != StatusBlocked {
		t.Fatalf("blocked user=%#v error=%v", result.user, result.err)
	}
	if err := store.AddOwnership(ctx, userID, relayID, latePeerID, false, false); !errors.Is(err, ErrAccessNotApproved) {
		t.Fatalf("late ownership after block error = %v, want ErrAccessNotApproved", err)
	}
	var enabled bool
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, ownedPeerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("owned peer remained enabled after the account committed as BLOCKED")
	}
}

type blockRelayUpdateBarrier struct {
	once     sync.Once
	released sync.Once
	entered  chan struct{}
	release  chan struct{}
}

func (b *blockRelayUpdateBarrier) unblock() {
	b.released.Do(func() { close(b.release) })
}

func (b *blockRelayUpdateBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "UPDATE wireguard_relays SET desired_revision=desired_revision+1") {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
		})
	}
	return ctx
}

func (*blockRelayUpdateBarrier) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestAddOwnershipRejectsNonApprovedUser(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Pending"}); err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, false)

	if err := store.AddOwnership(ctx, userID, relayID, peerID, false, false); err == nil {
		t.Fatal("AddOwnership() error = nil for a pending user")
	}
	var owners int
	var enabled bool
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM wireguard_vpn_bot_peer_owners WHERE peer_id=$1::uuid`, peerID).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT desired_revision FROM wireguard_relays WHERE id=$1::uuid`, relayID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if owners != 0 || enabled || revision != 0 {
		t.Fatalf("owners=%d enabled=%v revision=%d", owners, enabled, revision)
	}
}

func TestAddOwnershipAtomicallyActivatesApprovedPeer(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Approved"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveUser(ctx, userID, 7); err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, false)

	if err := store.AddOwnership(ctx, userID, relayID, peerID, false, false); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT desired_revision FROM wireguard_relays WHERE id=$1::uuid`, relayID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if !enabled || revision != 1 {
		t.Fatalf("enabled=%v revision=%d, want enabled peer at revision 1", enabled, revision)
	}
}

func TestSetStatusAtomicallyDisablesOwnedPeers(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Blocked"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveUser(ctx, userID, 7); err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, true)
	if _, err := pool.Exec(ctx, `INSERT INTO wireguard_vpn_bot_peer_owners(peer_id,telegram_user_id) VALUES($1::uuid,$2)`, peerID, userID); err != nil {
		t.Fatal(err)
	}

	user, err := store.BlockUser(ctx, userID, 7)
	if err != nil {
		t.Fatal(err)
	}
	var enabled bool
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT desired_revision FROM wireguard_relays WHERE id=$1::uuid`, relayID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if user.Status != StatusBlocked || enabled || revision != 1 {
		t.Fatalf("user=%s enabled=%v revision=%d", user.Status, enabled, revision)
	}
}

func TestEnsureAdminRecoversBlockedOwnedPeers(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	identity := Identity{TelegramUserID: userID, ChatID: userID, Username: "admin", DisplayName: "Admin"}
	if _, _, err := store.RequestAccess(ctx, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveUser(ctx, userID, userID); err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, false)
	if err := store.AddOwnership(ctx, userID, relayID, peerID, true, false); err != nil {
		t.Fatal(err)
	}
	blocked, err := store.BlockUser(ctx, userID, userID)
	if err != nil {
		t.Fatal(err)
	}

	recovered, err := store.EnsureAdmin(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	var enabled bool
	var desiredRevision int64
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT desired_revision FROM wireguard_relays WHERE id=$1::uuid`, relayID).Scan(&desiredRevision); err != nil {
		t.Fatal(err)
	}
	if recovered.Status != StatusApproved || recovered.AccessRevision != blocked.AccessRevision+1 || !enabled || desiredRevision != 3 {
		t.Fatalf("blocked=%#v recovered=%#v enabled=%v desiredRevision=%d", blocked, recovered, enabled, desiredRevision)
	}
}

func TestBeginApprovedDeliveryCommitsBeforeBlock(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Protected"}); err != nil {
		t.Fatal(err)
	}
	approved, err := store.SetStatus(ctx, userID, 7, StatusApproved)
	if err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, false)
	if err := store.AddOwnership(ctx, userID, relayID, peerID, false, false); err != nil {
		t.Fatal(err)
	}

	owner, eventID, err := store.BeginApprovedDelivery(ctx, userID, peerID, "conf")
	if err != nil {
		t.Fatal(err)
	}
	if owner.PeerID != peerID || owner.RelayID != relayID || eventID == "" {
		t.Fatalf("delivery start owner=%#v eventID=%q", owner, eventID)
	}
	var action, format string
	if err := pool.QueryRow(ctx, `SELECT action,details->>'format' FROM wireguard_vpn_bot_audit_events WHERE id=$1::uuid`, eventID).Scan(&action, &format); err != nil {
		t.Fatal(err)
	}
	if action != "CONFIG_DELIVERY_ATTEMPTED" || format != "conf" {
		t.Fatalf("delivery audit action=%q format=%q", action, format)
	}

	result, err := store.SetStatusIf(ctx, userID, 7, StatusApproved, approved.AccessRevision, StatusBlocked)
	if err != nil || result.Status != StatusBlocked {
		t.Fatalf("block result user=%#v error=%v", result, err)
	}
	var enabled bool
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("peer remained enabled after block")
	}
}

func TestBeginApprovedDeliveryReleasesSinglePoolConnection(t *testing.T) {
	pool, ctx := vpnBotSingleConnectionPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Single connection"}); err != nil {
		t.Fatal(err)
	}
	_, err := store.SetStatus(ctx, userID, 7, StatusApproved)
	if err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, true)
	if err := store.AddOwnership(ctx, userID, relayID, peerID, false, false); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.BeginApprovedDelivery(ctx, userID, peerID, "qr"); err != nil {
		t.Fatal(err)
	}
	queryCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var status Status
	if err := pool.QueryRow(queryCtx, `SELECT status FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID).Scan(&status); err != nil {
		t.Fatalf("next pool query blocked after BeginApprovedDelivery: %v", err)
	}
	if status != StatusApproved {
		t.Fatalf("status=%s, want APPROVED", status)
	}
}

func TestSetStatusRollsBackUserPeerAndRevisionTogether(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Rollback"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetStatus(ctx, userID, 7, StatusApproved); err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, true)
	if _, err := pool.Exec(ctx, `INSERT INTO wireguard_vpn_bot_peer_owners(peer_id,telegram_user_id) VALUES($1::uuid,$2)`, peerID, userID); err != nil {
		t.Fatal(err)
	}

	triggerName := fmt.Sprintf("vpnbot_fail_disable_%d", userID)
	functionName := triggerName + "_fn"
	functionSQL := fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $function$
BEGIN
	IF OLD.id = '%s'::uuid AND NEW.enabled = FALSE THEN
		RAISE EXCEPTION 'forced peer update failure';
	END IF;
	RETURN NEW;
END
$function$`, functionName, peerID)
	if _, err := pool.Exec(ctx, functionSQL); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE ON wireguard_peers FOR EACH ROW EXECUTE FUNCTION %s()`, triggerName, functionName)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON wireguard_peers`, triggerName))
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, functionName))
	})

	if _, err := store.SetStatus(ctx, userID, 7, StatusBlocked); err == nil {
		t.Fatal("SetStatus() error = nil, want forced peer update failure")
	}
	var status Status
	var enabled bool
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT status FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT desired_revision FROM wireguard_relays WHERE id=$1::uuid`, relayID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if status != StatusApproved || !enabled || revision != 0 {
		t.Fatalf("status=%s enabled=%v revision=%d, failed transition committed partially", status, enabled, revision)
	}
}

func TestSetStatusIfRejectsStaleAdminDecision(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	if _, _, err := store.RequestAccess(ctx, Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Stale"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetStatus(ctx, userID, 7, StatusApproved); err != nil {
		t.Fatal(err)
	}
	relayID, peerID := insertVPNBotPeer(t, pool, userID, true)
	if _, err := pool.Exec(ctx, `INSERT INTO wireguard_vpn_bot_peer_owners(peer_id,telegram_user_id) VALUES($1::uuid,$2)`, peerID, userID); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SetStatusIf(ctx, userID, 7, StatusPending, 1, StatusRejected); !errors.Is(err, ErrStaleDecision) {
		t.Fatalf("SetStatusIf() error = %v, want ErrStaleDecision", err)
	}
	if _, err := store.SetPeerLimitIf(ctx, userID, 7, 1, 5); !errors.Is(err, ErrStaleDecision) {
		t.Fatalf("SetPeerLimitIf() error = %v, want ErrStaleDecision", err)
	}
	var status Status
	var peerLimit int
	var enabled bool
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT status,peer_limit FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID).Scan(&status, &peerLimit); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT enabled FROM wireguard_peers WHERE id=$1::uuid`, peerID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT desired_revision FROM wireguard_relays WHERE id=$1::uuid`, relayID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if status != StatusApproved || peerLimit != 1 || !enabled || revision != 0 {
		t.Fatalf("status=%s limit=%d enabled=%v revision=%d, stale decision changed state", status, peerLimit, enabled, revision)
	}
}

func TestSetStatusIfRejectsCallbackFromPreviousApplication(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	store := NewStore(pool)
	userID := time.Now().UnixNano() & 0x3fffffffffffffff
	identity := Identity{TelegramUserID: userID, ChatID: userID, DisplayName: "Reopened"}
	initial, _, err := store.RequestAccess(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_audit_events WHERE actor_telegram_user_id=$1 OR target_telegram_user_id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID)
	})
	if initial.AccessRevision != 1 {
		t.Fatalf("initial access revision=%d, want 1", initial.AccessRevision)
	}
	rejected, err := store.SetStatusIf(ctx, userID, 7, StatusPending, initial.AccessRevision, StatusRejected)
	if err != nil {
		t.Fatal(err)
	}
	reopened, notify, err := store.RequestAccess(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	if !notify || rejected.AccessRevision != 2 || reopened.Status != StatusPending || reopened.AccessRevision != 3 {
		t.Fatalf("rejected=%#v reopened=%#v notify=%v", rejected, reopened, notify)
	}
	if _, err := store.SetStatusIf(ctx, userID, 7, StatusPending, initial.AccessRevision, StatusApproved); !errors.Is(err, ErrStaleDecision) {
		t.Fatalf("old SetStatusIf() error=%v, want ErrStaleDecision", err)
	}
	current, err := store.User(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != StatusPending || current.AccessRevision != reopened.AccessRevision {
		t.Fatalf("old callback changed reopened application=%#v", current)
	}
}

func vpnBotTestPool(t *testing.T) (*pgxpool.Pool, context.Context) {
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
	return pool, ctx
}

func vpnBotSingleConnectionPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1
	config.MinConns = 0
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}

func insertVPNBotPeer(t *testing.T, pool *pgxpool.Pool, userID int64, enabled bool) (string, string) {
	t.Helper()
	ctx := context.Background()
	var relayID, peerID string
	name := fmt.Sprintf("VPN bot atomic test %d", userID)
	if err := pool.QueryRow(ctx, `INSERT INTO wireguard_relays(id,name,public_endpoint,client_cidr,client_dns,interface_name,agent_token_hash,created_at,updated_at) VALUES(gen_random_uuid(),$1,'203.0.113.10:51820','10.89.0.0/29','1.1.1.1','wg-users','hash',now(),now()) RETURNING id::text`, name).Scan(&relayID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_peers WHERE relay_id=$1::uuid`, relayID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_relays WHERE id=$1::uuid`, relayID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_audit_events WHERE actor_telegram_user_id=$1 OR target_telegram_user_id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id=$1`, userID)
	})
	if err := pool.QueryRow(ctx, `INSERT INTO wireguard_peers(id,relay_id,name,public_key,private_key_ciphertext,private_key_nonce,assigned_ip,enabled,created_at,updated_at) VALUES(gen_random_uuid(),$1::uuid,'Phone',$2,'cipher','nonce','10.89.0.2',$3,now(),now()) RETURNING id::text`, relayID, fmt.Sprintf("public-%d", userID), enabled).Scan(&peerID); err != nil {
		t.Fatal(err)
	}
	return relayID, peerID
}

func TestPremiumIssuanceAndRevocation(t *testing.T) {
	pool, ctx := vpnBotTestPool(t)
	id := time.Now().UnixNano() & 0x3fffffffffffffff
	admin := id + 1
	store := NewStore(pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM wireguard_vpn_bot_audit_events WHERE target_telegram_user_id IN ($1,$2)`, id, admin)
		_, _ = pool.Exec(ctx, `DELETE FROM wireguard_vpn_bot_users WHERE telegram_user_id IN ($1,$2)`, id, admin)
	})
	identity := Identity{TelegramUserID: id, ChatID: id, DisplayName: "Demo"}
	u, _, err := store.RequestAccess(ctx, identity)
	if err != nil || u.PremiumAllowed {
		t.Fatal("new account must not have premium", err)
	}
	if _, err = store.SetPremiumIf(ctx, id, 7, u.AccessRevision, true); !errors.Is(err, ErrStaleDecision) {
		t.Fatal("pending account accepted grant", err)
	}
	if _, err = store.ApproveUser(ctx, id, 7); err != nil {
		t.Fatal(err)
	}
	u, err = store.SetPeerLimit(ctx, id, 7, 5)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	cipher, err := wireguard.NewCredentialsCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	wg := wireguard.NewService(pool, cipher)
	primary := fmt.Sprintf("vpn-%d.example", id)
	premium := "premium-" + primary
	var relays []wireguard.Relay
	for _, host := range []string{primary, premium} {
		for _, proto := range []string{wireguard.ProtocolWireGuard, wireguard.ProtocolAmneziaWG} {
			req := wireguard.CreateRelayRequest{Name: proto + " " + host, Protocol: proto, PublicEndpoint: host + ":51820", ClientCIDR: "10.89.0.0/28", ClientDNS: "10.89.0.1"}
			if proto == wireguard.ProtocolAmneziaWG {
				req.PublicEndpoint = host + ":51821"
				req.ClientCIDR = "10.90.0.0/28"
				req.ClientDNS = "10.90.0.1"
				req.AmneziaParameters = map[string]string{"Jc": "4", "Jmin": "40", "Jmax": "70", "S1": "24", "S2": "16", "S3": "8", "S4": "4", "H1": "101", "H2": "202", "H3": "303", "H4": "404"}
			}
			r, err := wg.CreateRelay(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(ctx, `DELETE FROM wireguard_peers WHERE relay_id=$1::uuid`, r.ID)
				_, _ = pool.Exec(ctx, `DELETE FROM wireguard_relays WHERE id=$1::uuid`, r.ID)
			})
			if err = wg.Heartbeat(ctx, r.ID, wireguard.Heartbeat{ServerPublicKey: key, PublicEndpoint: r.PublicEndpoint}); err != nil {
				t.Fatal(err)
			}
			relays = append(relays, r.Relay)
		}
	}
	bot := &fakeMessenger{}
	service := NewService(Config{AdminUserIDs: []int64{7, admin}, RelayID: relays[0].ID, PremiumHost: premium, LegacyHost: "legacy.example"}, store, wg, bot)
	press := func(user int64, action string) {
		t.Helper()
		err := service.Dispatch(ctx, telegram.InboundMessage{ChatID: user, UserID: user, MessageID: 12, ChatType: "private", Username: "demo", Text: action, Callback: true})
		if err != nil {
			t.Fatalf("dispatch %s: %v", action, err)
		}
	}
	last := func() string { return bot.buttons[len(bot.buttons)-1] }
	hidden := func() {
		t.Helper()
		for _, s := range []string{strings.Join(bot.messages, " "), strings.Join(bot.buttons, " "), bot.fileContent, bot.photoCaption, bot.fileCaption, fmt.Sprint(bot.edits)} {
			for _, word := range []string{"premium", "преми", "яндекс", "cloud", "обычный", relays[2].ID, relays[3].ID} {
				if strings.Contains(strings.ToLower(s), word) {
					t.Fatalf("restricted menu leaked %s", word)
				}
			}
		}
	}
	for _, action := range []string{"/start", "/help", "/tunnels", "vpn:create", "vpn:admin:self", "vpn:admin:users", createRelayCallback(relays[2]), createRelayCallback(relays[3]), adminDecisionCallback("grant", id, StatusApproved, u.AccessRevision)} {
		press(id, action)
	}
	hidden()
	if bot.documents != 0 || bot.photos != 0 {
		t.Fatal("forged callback delivered a profile")
	}
	// A profile created before tiering must still be usable without disclosing the new hostname.
	if _, err := wg.CreatePeer(ctx, relays[2].ID, wireguard.CreatePeerRequest{AutoNamePrefix: "old", ExpectedEndpoint: relays[0].PublicEndpoint}); err == nil {
		t.Fatal("stale relay endpoint accepted")
	}
	legacy, err := wg.CreatePeer(ctx, relays[2].ID, wireguard.CreatePeerRequest{AutoNamePrefix: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.AddOwnership(ctx, id, relays[2].ID, legacy.Peer.ID, false, true); !errors.Is(err, ErrAccessNotApproved) {
		t.Fatal("store accepted unapproved premium", err)
	}
	if err = store.AddOwnership(ctx, id, relays[2].ID, legacy.Peer.ID, false, false); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"vpn:config:", "vpn:qr:", "vpn:reissue:"} {
		press(id, action+legacy.Peer.ID)
	}
	hidden()
	if !strings.Contains(bot.fileContent, "Endpoint = legacy.example:51820") || bot.photos != 2 || bot.documents != 2 {
		t.Fatal("legacy delivery failed")
	}
	press(admin, "/start")
	home := last()
	press(admin, buttonCallback(t, home, "Мой доступ к Яндекс Cloud"))
	selfGrant := buttonCallback(t, last(), "Разрешить Яндекс Cloud")
	press(admin, selfGrant)
	card := bot.edits[len(bot.edits)-1].buttons
	selfRevoke := buttonCallback(t, card, "Запретить Яндекс Cloud")
	press(admin, buttonCallback(t, card, "➕ Новый туннель"))
	press(admin, buttonCallback(t, last(), "WireGuard · Яндекс Cloud"))
	if !strings.Contains(bot.fileContent, "Endpoint = "+relays[2].PublicEndpoint+"\n") || bot.documents != 3 || bot.photos != 3 {
		t.Fatal("administrator did not get their own Yandex profile")
	}
	press(admin, "/tunnels")
	if buttonCallback(t, last(), "➕ Новый туннель") != "vpn:create" {
		t.Fatal("administrator cannot add a second device")
	}
	press(7, "vpn:admin:users")
	if !strings.Contains(last(), "☑ Яндекс Cloud") {
		t.Fatal("granted access missing from user list")
	}
	press(7, selfRevoke)
	if a, err := store.User(ctx, admin); err != nil || !a.PremiumAllowed {
		t.Fatal("another admin revoked personal access", err)
	}
	press(admin, selfRevoke)
	press(admin, selfGrant)
	press(admin, "vpn:create")
	if strings.Contains(last(), relays[2].ID) || buttonCallback(t, last(), "Мой доступ к Яндекс Cloud") != "vpn:admin:self" {
		t.Fatal("stale grant restored self access or access shortcut missing")
	}
	*bot = fakeMessenger{}
	press(7, "/start")
	press(7, buttonCallback(t, last(), "Все пользователи"))
	if !strings.Contains(last(), fmt.Sprintf(":vpn:admin:user:%d", id)) {
		t.Fatal("approved user missing from admin list")
	}
	press(7, fmt.Sprintf("vpn:admin:user:%d", id))
	grant := buttonCallback(t, last(), "Разрешить Яндекс Cloud")
	press(7, grant)
	revoke := buttonCallback(t, bot.edits[len(bot.edits)-1].buttons, "Запретить Яндекс Cloud")
	for _, r := range relays[2:] {
		press(id, "vpn:create")
		press(id, buttonCallback(t, last(), protocolLabel(r.Protocol)+" · Яндекс Cloud"))
		if !strings.Contains(bot.fileContent, "Endpoint = "+r.PublicEndpoint+"\n") {
			t.Fatal("wrong endpoint")
		}
	}
	premiumFileName := bot.fileName
	if bot.photos != 2 || bot.documents != 2 {
		t.Fatal("missing premium delivery")
	}
	owners, err := store.OwnedPeers(ctx, id)
	if err != nil || len(owners) != 3 || !owners[1].Premium || !owners[2].Premium {
		t.Fatal("tier not persisted", err)
	}
	press(id, "vpn:list")
	if strings.Count(last(), "Яндекс Cloud") != 2 {
		t.Fatal("missing device labels")
	}
	press(7, revoke)
	press(7, grant)
	u, err = store.User(ctx, id)
	if err != nil || u.PremiumAllowed {
		t.Fatal("stale grant restored premium", err)
	}
	var changes int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM wireguard_vpn_bot_audit_events WHERE target_telegram_user_id=$1 AND actor_telegram_user_id=7 AND action='PREMIUM_CHANGED'`, id).Scan(&changes); err != nil || changes != 2 {
		t.Fatal("unexpected audit count", changes, err)
	}
	*bot = fakeMessenger{}
	press(id, "vpn:list")
	press(id, "vpn:create")
	for _, r := range relays[2:] {
		press(id, createRelayCallback(r))
	}
	for _, o := range owners[1:] {
		for _, action := range []string{"vpn:peer:", "vpn:config:", "vpn:qr:", "vpn:reissue-confirm:", "vpn:reissue:"} {
			press(id, action+o.PeerID)
		}
		if _, err = wg.ReissuePeerCredentialsForVPNBot(ctx, o.RelayID, o.PeerID, id); err == nil {
			t.Fatal("revocation did not stop key rotation")
		}
		if _, _, err = store.BeginApprovedDelivery(ctx, id, o.PeerID, "conf"); !errors.Is(err, ErrAccessNotApproved) {
			t.Fatal("revoked delivery accepted", err)
		}
	}
	hidden()
	if bot.photos != 0 || bot.documents != 0 {
		t.Fatal("revoked credential delivered")
	}
	press(id, "vpn:create")
	press(id, buttonCallback(t, last(), "AmneziaWG"))
	if bot.fileName == premiumFileName {
		t.Fatal("two hosts produced the same import filename")
	}
	if bot.documents != 1 || !strings.Contains(bot.fileContent, "Endpoint = "+primary+":51821") {
		t.Fatal("revocation affected standard access")
	}
}
