package wireguard

import (
	"context"
	"testing"
	"time"
)

func TestHeartbeatStoresOnlyMinutesWithTraffic(t *testing.T) {
	pool, service, relay, now := tracedWireGuardFixture(t, nil)
	ctx := context.Background()
	service.clock = func() time.Time { return now }
	peer, err := service.CreatePeer(ctx, relay.ID, CreatePeerRequest{Name: "Phone"})
	if err != nil {
		t.Fatal(err)
	}
	counter := PeerCounter{PublicKey: peer.Peer.PublicKey, RoutingTraffic: &RoutingTraffic{}}
	beat := func() {
		t.Helper()
		if err := service.Heartbeat(ctx, relay.ID, Heartbeat{
			ServerPublicKey: *relay.ServerPublicKey, PublicEndpoint: relay.PublicEndpoint,
			AppliedRevision: 1, Peers: []PeerCounter{counter},
		}); err != nil {
			t.Fatal(err)
		}
	}

	minute := now.Add(time.Minute)
	now = minute.Add(5 * time.Second)
	beat()
	now = now.Add(15 * time.Second)
	counter.RoutingTraffic.NonRUUploadBytes = 7
	beat()
	now = now.Add(15 * time.Second)
	counter.ReceiveBytes = 40
	counter.TransmitBytes = 60
	counter.RoutingTraffic = &RoutingTraffic{RUDownloadBytes: 11, RUUploadBytes: 13, NonRUDownloadBytes: 17, NonRUUploadBytes: 26}
	beat()
	now = minute.Add(time.Minute)
	counter.LatestHandshakeEpochSecond = now.Unix()
	beat() // The new handshake still refreshes current state with no traffic.

	var count int
	var recordedAt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT count(*), min(recorded_at) FROM wireguard_peer_metric_samples WHERE peer_id=$1::uuid
	`, peer.Peer.ID).Scan(&count, &recordedAt); err != nil {
		t.Fatal(err)
	}
	if count != 1 || !recordedAt.Equal(minute) {
		t.Fatalf("stored %d samples from %v, want one at %v", count, recordedAt, minute)
	}
	peers, err := service.ListPeers(ctx, relay.ID, "HOUR")
	if err != nil {
		t.Fatal(err)
	}
	want := TrafficTotals{
		DownloadBytes: 60, UploadBytes: 40, RUDownloadBytes: 11, RUUploadBytes: 13,
		NonRUDownloadBytes: 17, NonRUUploadBytes: 26,
	}
	current := peers[0]
	if current.Traffic.TrafficTotals != want || current.TotalReceiveBytes != 40 || current.TotalTransmitBytes != 60 {
		t.Fatalf("traffic = %+v, totals = %d/%d", current.Traffic, current.TotalReceiveBytes, current.TotalTransmitBytes)
	}
	if current.CurrentDownloadBytesPerSecond != 0 || current.CurrentUploadBytesPerSecond != 0 ||
		current.MetricsUpdatedAt == nil || !current.MetricsUpdatedAt.Equal(now) ||
		current.LatestHandshakeAt == nil || !current.LatestHandshakeAt.Equal(now) {
		t.Fatalf("current state after idle heartbeat = %+v", current)
	}
	now = minute.Add(time.Hour + 59*time.Second)
	metrics, err := service.Metrics(ctx, relay.ID, peer.Peer.ID, "HOUR")
	if err != nil {
		t.Fatal(err)
	}
	if metrics.Summary != want || len(metrics.Points) != 1 || !metrics.Points[0].BucketStart.Equal(minute) || !metrics.From.Equal(minute) {
		t.Fatalf("HOUR metrics at a partial minute = %+v, want %+v in the first point", metrics, want)
	}
}

func TestPeerMetricRetentionPreservesTrafficAndPublicRanges(t *testing.T) {
	pool, service, relay, now := tracedWireGuardFixture(t, nil)
	ctx := context.Background()
	service.clock = func() time.Time { return now }
	peer, err := service.CreatePeer(ctx, relay.ID, CreatePeerRequest{Name: "Phone"})
	if err != nil {
		t.Fatal(err)
	}
	idle, err := service.CreatePeer(ctx, relay.ID, CreatePeerRequest{Name: "Idle"})
	if err != nil {
		t.Fatal(err)
	}
	dayStart := now.Add(-24 * time.Hour)
	for _, sample := range []struct {
		peerID string
		at     time.Time
		bytes  int64
	}{
		{peer.Peer.ID, now.Add(-32 * 24 * time.Hour), 128},
		{peer.Peer.ID, dayStart.Add(-time.Minute), 16},
		{peer.Peer.ID, dayStart, 1},
		{peer.Peer.ID, dayStart.Add(2 * time.Minute), 2},
		{peer.Peer.ID, dayStart.Add(12 * time.Minute), 4},
		{peer.Peer.ID, dayStart.Add(15 * time.Minute), 32},
		{idle.Peer.ID, dayStart, 0},
		{peer.Peer.ID, now, 8},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO wireguard_peer_metric_samples
				(id, peer_id, recorded_at, download_bytes, upload_bytes, ru_download_bytes, ru_upload_bytes, non_ru_download_bytes, non_ru_upload_bytes, latest_handshake_at)
			VALUES (gen_random_uuid(), $1::uuid, $2, $3::bigint, $3*2, $3*3, $3*4, $3*5, $3*6, $2)
		`, sample.peerID, sample.at, sample.bytes); err != nil {
			t.Fatal(err)
		}
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `
		SELECT id FROM wireguard_peer_metric_samples
		WHERE peer_id=$1::uuid AND recorded_at=$2 FOR UPDATE
	`, peer.Peer.ID, dayStart); err != nil {
		t.Fatal(err)
	}

	beat := func() {
		t.Helper()
		if err := service.Heartbeat(ctx, relay.ID, Heartbeat{
			ServerPublicKey: *relay.ServerPublicKey, PublicEndpoint: relay.PublicEndpoint, AppliedRevision: 2,
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertSamples := func(phone, zero int) {
		t.Helper()
		var gotPhone, gotZero int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE peer_id=$1::uuid), count(*) FILTER (WHERE peer_id=$2::uuid)
			FROM wireguard_peer_metric_samples
			WHERE peer_id IN ($1::uuid, $2::uuid)
		`, peer.Peer.ID, idle.Peer.ID).Scan(&gotPhone, &gotZero); err != nil {
			t.Fatal(err)
		}
		if gotPhone != phone || gotZero != zero {
			t.Fatalf("stored samples = %d/%d, want %d/%d", gotPhone, gotZero, phone, zero)
		}
	}

	now = now.Add(5*time.Minute + 7*time.Second)
	beat()
	assertSamples(6, 0) // The locked group is intact. Expired and idle rows are gone.
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	beat()
	assertSamples(4, 0)
	service = NewService(pool, service.cipher)
	service.clock = func() time.Time { return now }
	beat() // Retrying cleanup after a process restart must not duplicate a rollup.
	assertSamples(4, 0)
	var handshake time.Time
	if err := pool.QueryRow(ctx, `
		SELECT latest_handshake_at FROM wireguard_peer_metric_samples WHERE peer_id=$1::uuid AND recorded_at=$2
	`, peer.Peer.ID, dayStart).Scan(&handshake); err != nil || !handshake.Equal(dayStart.Add(12*time.Minute)) {
		t.Fatalf("rollup handshake = %v, %v", handshake, err)
	}
	// One second before a quarter-hour boundary the two oldest points
	// must still be a full chart interval apart. The client sizes all
	// bars using the minimum distance between consecutive points.
	now = dayStart.Add(24*time.Hour + 14*time.Minute + 59*time.Second)
	for _, period := range []struct {
		name   string
		window time.Duration
		bytes  int64
	}{
		{"HOUR", time.Hour, 8},
		{"DAY", 24 * time.Hour, 47},
		{"WEEK", 7 * 24 * time.Hour, 63},
		{"MONTH", 30 * 24 * time.Hour, 63},
	} {
		want := TrafficTotals{
			DownloadBytes: period.bytes, UploadBytes: period.bytes * 2, RUDownloadBytes: period.bytes * 3,
			RUUploadBytes: period.bytes * 4, NonRUDownloadBytes: period.bytes * 5, NonRUUploadBytes: period.bytes * 6,
		}
		metrics, err := service.Metrics(ctx, relay.ID, peer.Peer.ID, period.name)
		if err != nil {
			t.Fatal(err)
		}
		precision := 15 * time.Minute
		if period.name == "HOUR" {
			precision = time.Minute
		}
		wantFrom := now.Add(-period.window).Truncate(precision)
		if metrics.Summary != want || !metrics.From.Equal(wantFrom) || !metrics.To.Equal(now) {
			t.Fatalf("%s metrics = %+v, want %+v in aligned window", period.name, metrics, want)
		}
		if period.name == "DAY" && (len(metrics.Points) != 3 || metrics.Points[0].DownloadBytes != 7 ||
			metrics.Points[1].DownloadBytes != 32 || metrics.Points[1].BucketStart.Sub(metrics.Points[0].BucketStart) != 15*time.Minute) {
			t.Fatalf("DAY points moved traffic across the next slot boundary: %+v", metrics.Points)
		}
		snapshot, err := service.Snapshot(ctx, relay.ID, period.name)
		if err != nil {
			t.Fatal(err)
		}
		preview := snapshot.PeerMetrics[peer.Peer.ID]
		if preview.Summary != want || snapshot.Peers[0].Traffic.TrafficTotals != want ||
			!preview.From.Equal(wantFrom) || !snapshot.Peers[0].Traffic.From.Equal(wantFrom) ||
			len(preview.Points) != len(metrics.Points) {
			t.Fatalf("%s snapshot lost traffic or changed its range", period.name)
		}
		for i, point := range preview.Points {
			if !point.BucketStart.Equal(metrics.Points[i].BucketStart) || point.DownloadBytes != metrics.Points[i].DownloadBytes {
				t.Fatalf("%s snapshot point %d differs from metrics", period.name, i)
			}
		}
		peers, err := service.ListPeers(ctx, relay.ID, period.name)
		if err != nil {
			t.Fatal(err)
		}
		if peers[0].Traffic.TrafficTotals != want || !peers[0].Traffic.From.Equal(wantFrom) {
			t.Fatalf("%s peer list traffic = %+v, want %+v", period.name, peers[0].Traffic, want)
		}
	}
}
