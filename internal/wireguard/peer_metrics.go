package wireguard

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	peerMetricRollup          = 15 * time.Minute
	peerMetricFineHistory     = 2 * time.Hour
	peerMetricCleanupInterval = 5 * time.Minute
	peerMetricCleanupTimeout  = time.Second
	peerMetricExpiryBatch     = 5000
	retentionPeriod           = 31 * 24 * time.Hour
	exitHealthCleanupInterval = time.Hour
	exitHealthCleanupTimeout  = 15 * time.Second
)

func recordPeerMetric(ctx context.Context, tx pgx.Tx, peerID string, now time.Time, download, upload int64, routing RoutingTraffic, handshake *time.Time) error {
	if download == 0 && upload == 0 && routing == (RoutingTraffic{}) {
		return nil
	}
	// The heartbeat holds the relay lock, so it can update or insert a minute
	// without competing with another writer of live samples for this peer.
	_, err := tx.Exec(ctx, `
		WITH written AS (
			UPDATE wireguard_peer_metric_samples
			SET download_bytes = download_bytes + $3, upload_bytes = upload_bytes + $4,
				ru_download_bytes = ru_download_bytes + $5, ru_upload_bytes = ru_upload_bytes + $6,
				non_ru_download_bytes = non_ru_download_bytes + $7, non_ru_upload_bytes = non_ru_upload_bytes + $8,
				latest_handshake_at = GREATEST(latest_handshake_at, $9::timestamptz)
			WHERE id = (
				SELECT id FROM wireguard_peer_metric_samples
				WHERE peer_id = $1::uuid AND recorded_at = $2
				LIMIT 1
			)
			RETURNING id
		)
		INSERT INTO wireguard_peer_metric_samples
			(id, peer_id, recorded_at, download_bytes, upload_bytes,
			 ru_download_bytes, ru_upload_bytes, non_ru_download_bytes, non_ru_upload_bytes, latest_handshake_at)
		SELECT gen_random_uuid(), $1::uuid, $2, $3, $4, $5, $6, $7, $8, $9
		WHERE NOT EXISTS (SELECT FROM written)
	`, peerID, now.Truncate(time.Minute), download, upload, routing.RUDownloadBytes, routing.RUUploadBytes,
		routing.NonRUDownloadBytes, routing.NonRUUploadBytes, handshake)
	return err
}

func peerMetricReadStart(from time.Time, chartBucket time.Duration) time.Time {
	// Query and display the same full first interval. Clipping only its
	// label would make chart bars collapse near a minute boundary.
	return from.Truncate(min(chartBucket, peerMetricRollup))
}

func (s *Service) runRetentionCleanup(ctx context.Context, relayID string, now time.Time) {
	s.retentionMu.Lock()
	cleanPeerMetrics := s.lastPeerMetricCleanup.IsZero() || now.Sub(s.lastPeerMetricCleanup) >= peerMetricCleanupInterval
	lastExitCleanup := s.lastExitHealthCleanup[relayID]
	cleanExitHealth := lastExitCleanup.IsZero() || now.Sub(lastExitCleanup) >= exitHealthCleanupInterval
	if cleanPeerMetrics {
		s.lastPeerMetricCleanup = now
	}
	if cleanExitHealth {
		s.lastExitHealthCleanup[relayID] = now
	}
	s.retentionMu.Unlock()

	cutoff := now.Add(-retentionPeriod)
	if cleanPeerMetrics {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), peerMetricCleanupTimeout)
		err := s.maintainPeerMetrics(cleanupCtx, cutoff.Truncate(peerMetricRollup), now.Add(-peerMetricFineHistory).Truncate(peerMetricRollup))
		cancel()
		if err != nil {
			slog.Warn("WireGuard peer metric retention cleanup failed", "error", err)
		}
	}
	if cleanExitHealth {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exitHealthCleanupTimeout)
		defer cancel()
		if _, err := s.pool.Exec(cleanupCtx, `DELETE FROM wireguard_exit_health_samples WHERE relay_id=$1::uuid AND recorded_at<$2`, relayID, cutoff); err != nil {
			slog.Warn("WireGuard exit health retention cleanup failed", "relay_id", relayID, "error", err)
		}
	}
}

func (s *Service) maintainPeerMetrics(ctx context.Context, expiryCutoff, rollupCutoff time.Time) error {
	if _, err := s.pool.Exec(ctx, `
		WITH expired AS (
			SELECT id FROM wireguard_peer_metric_samples
			WHERE recorded_at < $1
			ORDER BY recorded_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		DELETE FROM wireguard_peer_metric_samples AS sample
		USING expired
		WHERE sample.id = expired.id
	`, expiryCutoff, peerMetricExpiryBatch); err != nil {
		return err
	}

	// Compact one completed slot per pass. A row at its start may already be
	// a rollup, so include it whenever there are finer rows in the same slot.
	var at time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT recorded_at FROM wireguard_peer_metric_samples
		WHERE recorded_at >= $1 AND recorded_at < $2
			AND (recorded_at <> date_bin(make_interval(mins => $3), recorded_at, TIMESTAMPTZ 'epoch')
				OR (download_bytes, upload_bytes, ru_download_bytes, ru_upload_bytes, non_ru_download_bytes, non_ru_upload_bytes) = (0, 0, 0, 0, 0, 0))
		ORDER BY recorded_at DESC
		LIMIT 1
	`, expiryCutoff, rollupCutoff, int(peerMetricRollup/time.Minute)).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	start := at.Truncate(peerMetricRollup)
	// Update one row per peer and delete the remainder atomically. If a
	// peer's rows are locked elsewhere, leave that peer's whole slot intact.
	_, err = s.pool.Exec(ctx, `
		WITH expected AS (
			SELECT peer_id, count(*) AS samples FROM wireguard_peer_metric_samples
			WHERE recorded_at >= $1 AND recorded_at < $2
			GROUP BY peer_id
		),
		locked AS MATERIALIZED (
			SELECT * FROM wireguard_peer_metric_samples
			WHERE recorded_at >= $1 AND recorded_at < $2
			FOR UPDATE SKIP LOCKED
		),
		totals AS MATERIALIZED (
			SELECT peer_id, (array_agg(id ORDER BY recorded_at, id))[1] AS keeper,
				(count(*) > 1 OR min(recorded_at) <> $1) AS needs_update,
				sum(download_bytes) AS download_bytes, sum(upload_bytes) AS upload_bytes,
				sum(ru_download_bytes) AS ru_download_bytes, sum(ru_upload_bytes) AS ru_upload_bytes,
				sum(non_ru_download_bytes) AS non_ru_download_bytes, sum(non_ru_upload_bytes) AS non_ru_upload_bytes,
				max(latest_handshake_at) AS latest_handshake_at
			FROM locked JOIN expected USING (peer_id)
			GROUP BY peer_id, expected.samples
			HAVING count(*) = expected.samples
		),
		updated AS (
			UPDATE wireguard_peer_metric_samples AS sample
			SET recorded_at = $1, download_bytes = totals.download_bytes, upload_bytes = totals.upload_bytes,
				ru_download_bytes = totals.ru_download_bytes, ru_upload_bytes = totals.ru_upload_bytes,
				non_ru_download_bytes = totals.non_ru_download_bytes, non_ru_upload_bytes = totals.non_ru_upload_bytes,
				latest_handshake_at = totals.latest_handshake_at
			FROM totals
			WHERE sample.id = totals.keeper AND totals.needs_update
				AND (totals.download_bytes, totals.upload_bytes, totals.ru_download_bytes, totals.ru_upload_bytes,
					totals.non_ru_download_bytes, totals.non_ru_upload_bytes) <> (0, 0, 0, 0, 0, 0)
		)
		DELETE FROM wireguard_peer_metric_samples AS sample
		USING locked, totals
		WHERE sample.id = locked.id AND locked.peer_id = totals.peer_id
			AND (sample.id <> totals.keeper
				OR (totals.download_bytes, totals.upload_bytes, totals.ru_download_bytes, totals.ru_upload_bytes,
					totals.non_ru_download_bytes, totals.non_ru_upload_bytes) = (0, 0, 0, 0, 0, 0))
	`, start, start.Add(peerMetricRollup))
	return err
}
