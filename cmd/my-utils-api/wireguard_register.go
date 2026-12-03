package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/alexey-va/my-utils-api/internal/config"
	"github.com/alexey-va/my-utils-api/internal/store"
	"github.com/alexey-va/my-utils-api/internal/wireguard"
	"github.com/alexey-va/my-utils-api/internal/workout"
)

func runWireGuardRegisterAmneziaWG(ctx context.Context, input io.Reader, out io.Writer) error {
	var request wireguard.CreateRelayRequest
	decoder := json.NewDecoder(io.LimitReader(input, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return errors.New("expected an AmneziaWG relay configuration as JSON on stdin")
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected exactly one relay configuration")
	}
	request.Protocol = wireguard.ProtocolAmneziaWG

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return err
	}
	cipher, err := wireguard.NewCredentialsCipher(cfg.WireGuard.CredentialsEncryptionKey)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pool, err := store.Open(ctx, cfg.Postgres.URL())
	if err != nil {
		return errors.New("cannot connect to the My Utils database")
	}
	defer pool.Close()
	created, err := wireguard.NewService(pool, cipher).CreateRelay(ctx, request)
	if err != nil {
		var domainError *workout.Error
		if errors.As(err, &domainError) {
			return errors.New(domainError.Message)
		}
		return errors.New("cannot register AmneziaWG relay")
	}
	return json.NewEncoder(out).Encode(created)
}
