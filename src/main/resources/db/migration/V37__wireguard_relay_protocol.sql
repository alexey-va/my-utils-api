ALTER TABLE wireguard_relays
    ADD COLUMN protocol TEXT NOT NULL DEFAULT 'WIREGUARD',
    ADD COLUMN amnezia_parameters JSONB,
    ADD CONSTRAINT chk_wireguard_relay_protocol CHECK (
        (protocol = 'WIREGUARD' AND amnezia_parameters IS NULL)
        OR (protocol = 'AMNEZIAWG' AND interface_name = 'awg-users'
            AND amnezia_parameters IS NOT NULL AND jsonb_typeof(amnezia_parameters) = 'object')
    );
