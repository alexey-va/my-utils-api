ALTER TABLE wireguard_vpn_bot_users
    ADD COLUMN premium_allowed BOOLEAN NOT NULL DEFAULT FALSE;

-- Existing profiles keep the access they had before tiered issuance.
ALTER TABLE wireguard_vpn_bot_peer_owners
    ADD COLUMN premium BOOLEAN NOT NULL DEFAULT FALSE;
