package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/businessbot"
	"github.com/alexey-va/my-utils-api/internal/businesspush"
	"github.com/alexey-va/my-utils-api/internal/config"
	"github.com/alexey-va/my-utils-api/internal/httpapi"
	"github.com/alexey-va/my-utils-api/internal/openrouter"
	"github.com/alexey-va/my-utils-api/internal/store"
	"github.com/alexey-va/my-utils-api/internal/telegram"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func configureBusinessPush(redisClient *redis.Client) (httpapi.BusinessPushConfig, error) {
	key := strings.TrimSpace(os.Getenv("BUSINESS_PUSH_VAPID_PRIVATE_KEY"))
	if key == "" {
		return httpapi.BusinessPushConfig{}, nil
	}
	owner, err := uuid.Parse(os.Getenv("BUSINESS_WORKSPACE_OWNER_ID"))
	if err != nil || owner == uuid.Nil {
		return httpapi.BusinessPushConfig{}, errors.New("business Web Push requires a workspace owner")
	}
	push, err := businesspush.New(redisClient, key)
	if err != nil {
		return httpapi.BusinessPushConfig{}, err
	}
	return httpapi.BusinessPushConfig{Owner: owner.String(), Service: push}, nil
}

func configureBusinessTelegram(cfg config.Config, proxy *url.URL, users *store.UserStore, service *business.Service, model *openrouter.Client, redisClient *redis.Client, push *businesspush.Service) (*telegram.Runner, *businessbot.Notifications, error) {
	token := strings.TrimSpace(os.Getenv("BUSINESS_TELEGRAM_BOT_TOKEN"))
	if token == "" && push == nil {
		return nil, nil, nil
	}
	owner, ownerErr := uuid.Parse(os.Getenv("BUSINESS_WORKSPACE_OWNER_ID"))
	if ownerErr != nil || owner == uuid.Nil {
		return nil, nil, errors.New("business notifications require a workspace owner")
	}
	var paymentPush businessbot.PaymentPush
	if push != nil {
		paymentPush = push
	}
	ready := func(ctx context.Context) bool {
		user, err := users.FindByID(ctx, owner.String())
		return err == nil && user.Role == "ADMIN" && !user.MustChangePassword
	}
	if token == "" {
		notifications := businessbot.NewNotifications(service, redisClient, owner.String(), nil, ready, paymentPush)
		return nil, notifications, nil
	}
	userID, userErr := strconv.ParseInt(os.Getenv("BUSINESS_TELEGRAM_USER_ID"), 10, 64)
	if userErr != nil || userID <= 0 || model == nil {
		return nil, nil, errors.New("business Telegram requires an allowed Telegram user and OpenRouter")
	}
	if token == strings.TrimSpace(cfg.Telegram.BotToken) || token == strings.TrimSpace(cfg.VPNTelegram.BotToken) {
		return nil, nil, errors.New("business Telegram requires its own bot token")
	}
	client := telegram.NewClient(token, "https://api.telegram.org", proxy)
	assistant := businessbot.NewAssistant(model, service)
	dispatcher := businessbot.NewTelegram(owner.String(), userID, ready, client, service, assistant)
	if os.Getenv("BUSINESS_GMAIL_DRAFTS") == "1" {
		dispatcher.EnableGmailDrafts()
	}
	runner := telegram.NewRunner(client, dispatcher, true)
	notifications := businessbot.NewNotifications(service, redisClient, owner.String(), dispatcher.Send, ready, paymentPush)
	return runner, notifications, nil
}
