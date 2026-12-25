package vpnbot

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexey-va/my-utils-api/internal/telegram"
	"github.com/alexey-va/my-utils-api/internal/wireguard"
	"github.com/alexey-va/my-utils-api/internal/workout"
	"github.com/jackc/pgx/v5"
	qrcode "github.com/skip2/go-qrcode"
)

type Messenger interface {
	SendHTMLMessage(context.Context, int64, string, string) (int, error)
	EditHTMLMessageWithButtons(context.Context, int64, int, string, string) error
	SendPhoto(context.Context, int64, []byte, string) error
	SendDocument(context.Context, int64, []byte, string, string, string) error
	SetMyCommands(context.Context, []telegram.BotCommand) error
	SetMyCommandsForChat(context.Context, int64, []telegram.BotCommand) error
}

type WireGuard interface {
	ListRelays(context.Context) ([]wireguard.Relay, error)
	ListPeers(context.Context, string, string) ([]wireguard.Peer, error)
	CreatePeer(context.Context, string, wireguard.CreatePeerRequest) (wireguard.PeerCredentials, error)
	Credentials(context.Context, string, string) (wireguard.PeerCredentials, error)
	Metrics(context.Context, string, string, string) (wireguard.Metrics, error)
	RenamePeerForVPNBot(context.Context, string, string, int64, string) (wireguard.Peer, error)
	ReissuePeerCredentialsForVPNBot(context.Context, string, string, int64) (wireguard.PeerCredentials, error)
	DeletePeer(context.Context, string, string) error
	DeletePeerForVPNBot(context.Context, string, string, int64) (wireguard.Peer, error)
}

type Repository interface {
	User(context.Context, int64) (User, error)
	EnsureAdmin(context.Context, Identity) (User, error)
	RequestAccess(context.Context, Identity) (User, bool, error)
	DeletePreviewUser(context.Context, int64, int64) error
	TouchIdentity(context.Context, Identity) error
	ListUsers(context.Context, int) ([]User, error)
	SetStatusIf(context.Context, int64, int64, Status, int64, Status) (User, error)
	SetPeerLimitIf(context.Context, int64, int64, int64, int) (User, error)
	SetPremiumIf(context.Context, int64, int64, int64, bool) (User, error)
	OwnedPeers(context.Context, int64) ([]PeerOwnership, error)
	AddOwnership(context.Context, int64, string, string, bool, bool) error
	Ownership(context.Context, int64, string) (PeerOwnership, error)
	BeginApprovedDelivery(context.Context, int64, string, string) (PeerOwnership, string, error)
	CompleteEvent(context.Context, string, string, map[string]any) error
}

type Config struct {
	RelayID      string
	PremiumHost  string
	LegacyHost   string
	AdminUserIDs []int64
}

type Service struct {
	config                  Config
	store                   Repository
	wg                      WireGuard
	bot                     Messenger
	admins                  map[int64]bool
	commandMu               sync.Mutex
	adminCommandsConfigured map[int64]bool
	previewMu               sync.Mutex
	newUserPreviews         map[int64]int64
	renameMu                sync.Mutex
	pendingRenames          map[int64]pendingRename
	issuanceLocks           [128]sync.Mutex
}

type pendingRename struct {
	PeerID    string
	RelayID   string
	Protocol  string
	Premium   bool
	MessageID int
}

const (
	previewUserIDBase int64 = 8_000_000_000_000_000_000
	maxPreviewAdminID int64 = 1_000_000_000_000_000_000
)

var errTelegramDeliveryUnknown = errors.New("Telegram credential delivery result is unknown")

func NewService(config Config, store Repository, wg WireGuard, bot Messenger) *Service {
	admins := make(map[int64]bool, len(config.AdminUserIDs))
	for _, id := range config.AdminUserIDs {
		if id > 0 {
			admins[id] = true
		}
	}
	config.RelayID = strings.TrimSpace(config.RelayID)
	return &Service{
		config: config, store: store, wg: wg, bot: bot, admins: admins,
		adminCommandsConfigured: make(map[int64]bool, len(admins)),
		newUserPreviews:         make(map[int64]int64, len(admins)),
		pendingRenames:          make(map[int64]pendingRename),
	}
}

func (s *Service) Name() string { return "vpn-telegram-menu" }

func (s *Service) Warm(ctx context.Context) error {
	userCommands := []telegram.BotCommand{
		{Command: "start", Description: "Открыть VPN-меню или отправить заявку"},
		{Command: "tunnels", Description: "Мои устройства"},
		{Command: "help", Description: "Инструкция по установке"},
	}
	if err := s.bot.SetMyCommands(ctx, userCommands); err != nil {
		return err
	}
	return nil
}

func (s *Service) Dispatch(ctx context.Context, message telegram.InboundMessage) error {
	if message.UserID <= 0 || message.ChatID == 0 {
		return nil
	}
	if message.ChatID != message.UserID || (message.ChatType != "" && message.ChatType != "private") {
		_, err := s.bot.SendHTMLMessage(ctx, message.ChatID, "Этот бот работает только в личном чате.", "")
		return err
	}
	text := normalizeCommand(message.Text)
	if s.admins[message.UserID] {
		s.ensureAdminCommands(ctx, message.UserID)
		if previewUserID, previewing := s.newUserPreview(message.UserID); previewing {
			if text == "/admin" || text == "vpn:preview:exit" {
				if err := s.resetPreviewUser(ctx, message.UserID, previewUserID); err != nil {
					return err
				}
				s.endNewUserPreview(message.UserID)
				return s.dispatchAdmin(ctx, message, "/admin")
			}
			if strings.HasPrefix(text, "vpn:admin:") {
				return s.dispatchAdmin(ctx, message, text)
			}
			if text == "vpn:preview:start" {
				text = "/start"
			}
			previewMessage := message
			previewMessage.UserID = previewUserID
			previewMessage.Username = ""
			previewMessage.FirstName = "Тестовый новичок"
			previewMessage.LastName = ""
			return s.dispatchUser(ctx, previewMessage, text)
		}
		if text == "/start" {
			text = "/admin"
		}
		return s.dispatchAdmin(ctx, message, text)
	}
	return s.dispatchUser(ctx, message, text)
}

func (s *Service) ensureAdminCommands(ctx context.Context, adminID int64) {
	s.commandMu.Lock()
	if s.adminCommandsConfigured[adminID] {
		s.commandMu.Unlock()
		return
	}
	s.commandMu.Unlock()
	commands := []telegram.BotCommand{
		{Command: "start", Description: "Главное меню администратора"},
		{Command: "tunnels", Description: "Мои устройства"},
		{Command: "help", Description: "Как подключить VPN"},
	}
	if err := s.bot.SetMyCommandsForChat(ctx, adminID, commands); err != nil {
		slog.WarnContext(ctx, "VPN bot admin command menu setup failed", "admin_id", adminID, "error", err)
		return
	}
	s.commandMu.Lock()
	s.adminCommandsConfigured[adminID] = true
	s.commandMu.Unlock()
}

func (s *Service) newUserPreview(userID int64) (int64, bool) {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	previewUserID, ok := s.newUserPreviews[userID]
	return previewUserID, ok
}

func (s *Service) setNewUserPreview(adminID, previewUserID int64) {
	s.previewMu.Lock()
	s.newUserPreviews[adminID] = previewUserID
	s.previewMu.Unlock()
}

func (s *Service) endNewUserPreview(userID int64) {
	s.previewMu.Lock()
	delete(s.newUserPreviews, userID)
	s.previewMu.Unlock()
}

func previewUserID(adminID int64) (int64, error) {
	if adminID <= 0 || adminID > maxPreviewAdminID {
		return 0, fmt.Errorf("Telegram admin ID is outside the preview range")
	}
	return previewUserIDBase + adminID, nil
}

func isPreviewUserID(userID int64) bool {
	return userID > previewUserIDBase && userID <= previewUserIDBase+maxPreviewAdminID
}

func (s *Service) resetPreviewUser(ctx context.Context, adminID, userID int64) error {
	user, err := s.store.User(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if user.ChatID != adminID {
		return fmt.Errorf("preview user belongs to another chat")
	}
	owned, err := s.store.OwnedPeers(ctx, userID)
	if err != nil {
		return err
	}
	for _, owner := range owned {
		if err := s.wg.DeletePeer(ctx, owner.RelayID, owner.PeerID); err != nil {
			return fmt.Errorf("delete preview WireGuard peer %s: %w", owner.PeerID, err)
		}
	}
	return s.store.DeletePreviewUser(ctx, userID, adminID)
}

func (s *Service) previewAdmin(userID int64) (int64, bool) {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	for adminID, previewUserID := range s.newUserPreviews {
		if previewUserID == userID {
			return adminID, true
		}
	}
	return 0, false
}

// The single Telegram runner orders each chat, but the admin acts from a
// different chat. Finish a key rotation and its two sends before revoking
// access. Bounded stripes avoid retaining a mutex per visitor.
func (s *Service) issuanceLock(id int64) *sync.Mutex {
	return &s.issuanceLocks[id%int64(len(s.issuanceLocks))]
}

func (s *Service) dispatchUser(ctx context.Context, message telegram.InboundMessage, text string) error {
	lock := s.issuanceLock(message.UserID)
	lock.Lock()
	defer lock.Unlock()
	identity := identityFrom(message)
	user, err := s.store.User(ctx, message.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		s.clearPendingRename(message.UserID)
		if text != "/start" && text != "vpn:request" {
			_, sendErr := s.bot.SendHTMLMessage(ctx, message.ChatID, "Нажми /start, чтобы отправить заявку на VPN.", "")
			return sendErr
		}
		return s.requestAccess(ctx, identity)
	}
	if err != nil {
		return err
	}
	if err := s.store.TouchIdentity(ctx, identity); err != nil {
		return err
	}
	user.Identity = identity
	if user.Status != StatusApproved {
		s.clearPendingRename(user.TelegramUserID)
	}
	if (text == "/start" || text == "vpn:request") && user.Status == StatusRejected {
		return s.requestAccess(ctx, identity)
	}
	switch user.Status {
	case StatusPending:
		return s.sendPending(ctx, user.ChatID)
	case StatusRejected:
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Заявка отклонена. Можно отправить новую заявку.", "Отправить заявку:vpn:request")
		return err
	case StatusBlocked:
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Доступ к VPN-боту заблокирован администратором.", "")
		return err
	case StatusApproved:
		return s.dispatchApproved(ctx, user, message, text)
	default:
		return fmt.Errorf("unsupported VPN bot status %q", user.Status)
	}
}

func (s *Service) requestAccess(ctx context.Context, identity Identity) error {
	user, notify, err := s.store.RequestAccess(ctx, identity)
	if err != nil {
		return err
	}
	if notify {
		for _, adminID := range s.adminRecipients(user.TelegramUserID) {
			text := fmt.Sprintf("<b>Новая заявка на VPN</b>\n%s\n<code>%d</code>", userLabel(user), user.TelegramUserID)
			buttons := fmt.Sprintf("✅ Одобрить:%s,❌ Отклонить:%s", adminDecisionCallback("approve", user.TelegramUserID, StatusPending, user.AccessRevision), adminDecisionCallback("reject", user.TelegramUserID, StatusPending, user.AccessRevision))
			if _, sendErr := s.bot.SendHTMLMessage(ctx, adminID, text, buttons); sendErr != nil {
				slog.WarnContext(ctx, "VPN bot admin notification failed", "admin_id", adminID, "error", sendErr)
			}
		}
	}
	return s.sendPending(ctx, user.ChatID)
}

func (s *Service) sendPending(ctx context.Context, chatID int64) error {
	_, err := s.bot.SendHTMLMessage(ctx, chatID, "<b>Заявка отправлена</b>\nАдминистратор должен одобрить доступ. Бот напишет сюда после решения.", "Обновить статус:vpn:home")
	return err
}

func (s *Service) dispatchApproved(ctx context.Context, user User, message telegram.InboundMessage, text string) error {
	if message.Callback && strings.HasPrefix(text, "vpn:rename-cancel:") {
		peerID := strings.TrimPrefix(text, "vpn:rename-cancel:")
		s.clearPendingRename(user.TelegramUserID)
		return s.sendPeer(ctx, user, peerID, message.MessageID)
	}
	if message.Callback && strings.HasPrefix(text, "vpn:rename:") {
		return s.beginRename(ctx, user, strings.TrimPrefix(text, "vpn:rename:"), message.MessageID)
	}
	if pending, ok := s.pendingRename(user.TelegramUserID); ok {
		if !message.Callback && !strings.HasPrefix(text, "/") {
			return s.renameTunnel(ctx, user, pending, text)
		}
		s.clearPendingRename(user.TelegramUserID)
	}
	switch {
	case text == "/start", text == "/menu", text == "vpn:home", text == "":
		return s.sendHome(ctx, user)
	case text == "/help", text == "vpn:help":
		return s.sendHelp(ctx, user.ChatID, "")
	case text == "/tunnels", text == "vpn:list":
		return s.sendTunnelList(ctx, user)
	case text == "vpn:create", message.Callback && strings.HasPrefix(text, "vpn:create:"):
		return s.createTunnel(ctx, user, text)
	case strings.HasPrefix(text, "vpn:peer:"):
		messageID := 0
		if message.Callback {
			messageID = message.MessageID
		}
		return s.sendPeer(ctx, user, strings.TrimPrefix(text, "vpn:peer:"), messageID)
	case strings.HasPrefix(text, "vpn:config:"):
		return s.sendConfig(ctx, user, strings.TrimPrefix(text, "vpn:config:"))
	case strings.HasPrefix(text, "vpn:qr:"):
		return s.sendQR(ctx, user, strings.TrimPrefix(text, "vpn:qr:"))
	case strings.HasPrefix(text, "vpn:stats:"):
		return s.sendStats(ctx, user, strings.TrimPrefix(text, "vpn:stats:"))
	case strings.HasPrefix(text, "vpn:reissue-confirm:"):
		peerID := strings.TrimPrefix(text, "vpn:reissue-confirm:")
		return s.confirmReissue(ctx, user, peerID)
	case message.Callback && strings.HasPrefix(text, "vpn:reissue:"):
		return s.reissue(ctx, user, strings.TrimPrefix(text, "vpn:reissue:"))
	case strings.HasPrefix(text, "vpn:delete-confirm:"):
		peerID := strings.TrimPrefix(text, "vpn:delete-confirm:")
		return s.confirmDelete(ctx, user, peerID)
	case message.Callback && strings.HasPrefix(text, "vpn:delete:"):
		return s.deleteTunnel(ctx, user, strings.TrimPrefix(text, "vpn:delete:"))
	default:
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Используй кнопки меню — VPN-бот не интерпретирует свободный текст.", "Меню:vpn:home")
		return err
	}
}

func (s *Service) sendHome(ctx context.Context, user User) error {
	owned, err := s.store.OwnedPeers(ctx, user.TelegramUserID)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("<b>VPN</b>\nТуннелей: <code>%s</code>", s.tunnelCountLabel(user, len(owned)))
	buttons := "➕ Новый туннель:vpn:create;Мои устройства:vpn:list;Как подключиться:vpn:help"
	_, err = s.bot.SendHTMLMessage(ctx, user.ChatID, text, buttons)
	return err
}

func (s *Service) sendHelp(ctx context.Context, chatID int64, protocol string) error {
	const wgApp = `<a href="https://www.wireguard.com/install/">WireGuard</a>`
	const awgApp = `<a href="https://docs.amnezia.org/ru/documentation/instructions/use-amneziawg-app/">AmneziaWG</a>`
	app := wgApp + " или " + awgApp + " — протокол указан в карточке устройства"
	switch protocol {
	case wireguard.ProtocolWireGuard:
		app = wgApp
	case wireguard.ProtocolAmneziaWG:
		app = awgApp
	}
	text := "<b>Как подключить VPN</b>\n\n1. Установи " + app + ".\n2. В приложении добавь туннель из присланного файла <code>.conf</code>. На телефоне также можно отсканировать QR с другого экрана.\n3. Включи туннель.\n\nФайл и QR содержат приватный ключ. Храни их у себя."
	_, err := s.bot.SendHTMLMessage(ctx, chatID, text, "Мои устройства:vpn:list,Главное меню:vpn:home")
	return err
}

func (s *Service) sendTunnelList(ctx context.Context, user User) error {
	owned, peers, err := s.ownedPeers(ctx, user.TelegramUserID)
	if err != nil {
		return err
	}
	if len(owned) == 0 {
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "<b>Мои устройства</b>\nСоздай туннель для первого устройства.", "➕ Новый туннель:vpn:create;Главное меню:vpn:home")
		return err
	}
	rows := make([]string, 0, len(owned)+1)
	for _, ownership := range owned {
		if peer, ok := peers[ownership.PeerID]; ok {
			rows = append(rows, fmt.Sprintf("%s · %s:vpn:peer:%s", buttonText(peer.Name), profileLabel(ownership.Protocol, ownership.Premium && user.PremiumAllowed), peer.ID))
		}
	}
	if s.admins[user.TelegramUserID] || len(owned) < user.PeerLimit {
		rows = append(rows, "➕ Новый туннель:vpn:create")
	}
	rows = append(rows, "Главное меню:vpn:home")
	_, err = s.bot.SendHTMLMessage(ctx, user.ChatID, fmt.Sprintf("<b>Мои устройства</b>\nТуннелей: <code>%s</code>", s.tunnelCountLabel(user, len(owned))), strings.Join(rows, ";"))
	return err
}

const selfAccessButton = "Мой доступ к Яндекс Cloud:vpn:admin:self"

func (s *Service) createTunnel(ctx context.Context, user User, callback string) error {
	owned, err := s.store.OwnedPeers(ctx, user.TelegramUserID)
	if err != nil {
		return err
	}
	if !s.admins[user.TelegramUserID] && len(owned) >= user.PeerLimit {
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Достигнут лимит туннелей. Администратор может увеличить его.", "Мои устройства:vpn:list")
		return err
	}
	relays, err := s.wg.ListRelays(ctx)
	if err != nil {
		return err
	}
	options, ambiguous := tunnelRelays(relays, s.config.RelayID)
	// Never treat a misconfigured primary as a public option.
	if len(options) > 0 && s.isPremium(options[0]) {
		options = nil
	}
	if user.PremiumAllowed && s.config.PremiumHost != "" {
		var id string
		for _, r := range relays {
			if r.Protocol == wireguard.ProtocolWireGuard && s.isPremium(r) && relayInitialized(r) {
				if id != "" {
					id = ""
					break
				}
				id = r.ID
			}
		}
		if id != "" {
			extra, _ := tunnelRelays(relays, id)
			options = append(options, extra...)
		}
	}
	showSelfAccess := s.admins[user.TelegramUserID] && s.config.PremiumHost != "" && !user.PremiumAllowed
	if !showSelfAccess && callback == "vpn:create" && len(options) == 1 && !ambiguous && !s.isPremium(options[0]) {
		return s.createTunnelOnRelay(ctx, user, options[0])
	}
	if callback != "vpn:create" {
		for _, relay := range options {
			if callback == createRelayCallback(relay) {
				return s.createTunnelOnRelay(ctx, user, relay)
			}
		}
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Этот вариант подключения больше недоступен. Открой главное меню и выбери туннель заново.", "Главное меню:vpn:home")
		return err
	}
	if len(options) == 0 {
		_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Сервер VPN ещё не готов. Попробуй создать туннель позже.", "Главное меню:vpn:home")
		return err
	}
	prompt := "<b>Новый туннель</b>\nВ каком приложении будешь подключаться?"
	if ambiguous && len(options) == 1 {
		slog.WarnContext(ctx, "VPN bot found multiple AmneziaWG relays for its WireGuard endpoint", "relay_id", s.config.RelayID)
		prompt = "<b>Новый туннель</b>\nСейчас можно создать туннель WireGuard. AmneziaWG временно недоступен."
	}
	var rows []string
	for _, relay := range options {
		rows = append(rows, profileLabel(relay.Protocol, s.isPremium(relay))+":"+createRelayCallback(relay))
	}
	if showSelfAccess {
		rows = append(rows, selfAccessButton)
	}
	rows = append(rows, "Отмена:vpn:home")
	_, err = s.bot.SendHTMLMessage(ctx, user.ChatID, prompt, strings.Join(rows, ";"))
	return err
}

func (s *Service) isPremium(relay wireguard.Relay) bool {
	return s.config.PremiumHost != "" && endpointHost(relay.PublicEndpoint) == s.config.PremiumHost
}

func profileLabel(protocol string, premium bool) string {
	label := protocolLabel(protocol)
	if premium {
		label += " · Яндекс Cloud"
	}
	return label
}

// Profiles issued before the second host keep their original, neutral endpoint.
// Use the same rendered config for the file and QR code.
func (s *Service) profileConfig(credentials wireguard.PeerCredentials, owner PeerOwnership) wireguard.PeerCredentials {
	if owner.Premium || s.config.PremiumHost == "" || s.config.LegacyHost == "" {
		return credentials
	}
	lines := strings.Split(credentials.ClientConfig, "\n")
	for i, line := range lines {
		if endpoint, ok := strings.CutPrefix(line, "Endpoint = "); ok && endpointHost(endpoint) == s.config.PremiumHost {
			_, port, _ := net.SplitHostPort(endpoint)
			lines[i] = "Endpoint = " + net.JoinHostPort(s.config.LegacyHost, port)
		}
	}
	credentials.ClientConfig = strings.Join(lines, "\n")
	return credentials
}

func tunnelRelays(relays []wireguard.Relay, primaryID string) (options []wireguard.Relay, ambiguous bool) {
	var host string
	for _, relay := range relays {
		if strings.EqualFold(relay.ID, primaryID) && relay.Protocol == wireguard.ProtocolWireGuard && relayInitialized(relay) {
			options = append(options, relay)
			host = endpointHost(relay.PublicEndpoint)
			break
		}
	}
	if host == "" {
		return nil, false
	}
	for _, relay := range relays {
		if relay.Protocol != wireguard.ProtocolAmneziaWG || !relayInitialized(relay) || endpointHost(relay.PublicEndpoint) != host {
			continue
		}
		if len(options) == 2 {
			return options[:1], true
		}
		options = append(options, relay)
	}
	return options, false
}

func relayInitialized(relay wireguard.Relay) bool {
	return relay.ServerPublicKey != nil && strings.TrimSpace(*relay.ServerPublicKey) != ""
}

func endpointHost(endpoint string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(endpoint))
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func createRelayCallback(relay wireguard.Relay) string {
	return "vpn:create:" + relay.Protocol + ":" + relay.ID
}

func protocolLabel(protocol string) string {
	switch protocol {
	case wireguard.ProtocolWireGuard:
		return "WireGuard"
	case wireguard.ProtocolAmneziaWG:
		return "AmneziaWG"
	default:
		return "VPN"
	}
}

func (s *Service) createTunnelOnRelay(ctx context.Context, user User, relay wireguard.Relay) error {
	prefix := strings.TrimSpace(user.Username)
	if prefix == "" {
		prefix = strings.TrimSpace(user.DisplayName)
	}
	if prefix == "" {
		prefix = "vpn"
	}
	disabled := false
	credentials, err := s.wg.CreatePeer(ctx, relay.ID, wireguard.CreatePeerRequest{AutoNamePrefix: prefix, AutoNameOwnerID: user.TelegramUserID, ExpectedEndpoint: relay.PublicEndpoint, Category: "VPN bot", Enabled: &disabled})
	if err != nil {
		return err
	}
	if err := s.store.AddOwnership(ctx, user.TelegramUserID, relay.ID, credentials.Peer.ID, s.admins[user.TelegramUserID], s.isPremium(relay)); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		cleanupErr := s.wg.DeletePeer(cleanupCtx, relay.ID, credentials.Peer.ID)
		cancel()
		if cleanupErr != nil {
			return errors.Join(err, fmt.Errorf("delete unowned disabled WireGuard peer: %w", cleanupErr))
		}
		if errors.Is(err, ErrPeerLimitReached) {
			_, sendErr := s.bot.SendHTMLMessage(ctx, user.ChatID, "Достигнут лимит туннелей. Администратор может увеличить его.", "Мои устройства:vpn:list")
			return sendErr
		}
		if errors.Is(err, ErrAccessNotApproved) {
			_, sendErr := s.bot.SendHTMLMessage(ctx, user.ChatID, "Доступ к VPN уже не одобрен. Новый туннель не создан. Обнови меню.", "Обновить:vpn:home")
			return sendErr
		}
		return err
	}
	if _, err := s.bot.SendHTMLMessage(ctx, user.ChatID, fmt.Sprintf("<b>Туннель создан</b>\n%s · %s · <code>%s</code>", html.EscapeString(credentials.Peer.Name), profileLabel(relay.Protocol, s.isPremium(relay)), html.EscapeString(credentials.Peer.AssignedIP)), ""); err != nil {
		slog.WarnContext(ctx, "VPN bot tunnel-created message failed", "peer_id", credentials.Peer.ID, "error", err)
	}
	s.notifyAdminsOfTunnelMutation(ctx, user, credentials.Peer, "создан")
	return s.deliverCredentials(ctx, user, s.profileConfig(credentials, PeerOwnership{Premium: s.isPremium(relay)}), relay.Protocol)
}

func (s *Service) sendPeer(ctx context.Context, user User, peerID string, messageID int) error {
	owner, err := s.store.Ownership(ctx, user.TelegramUserID, peerID)
	if err != nil {
		return s.notOwned(ctx, user.ChatID)
	}
	peers, err := s.wg.ListPeers(ctx, owner.RelayID, "MONTH")
	if err != nil {
		return err
	}
	for _, peer := range peers {
		if peer.ID != peerID {
			continue
		}
		text, buttons := peerCard(peer, owner.Protocol, owner.Premium, user.PremiumAllowed)
		if messageID > 0 {
			return s.bot.EditHTMLMessageWithButtons(ctx, user.ChatID, messageID, text, buttons)
		}
		_, err = s.bot.SendHTMLMessage(ctx, user.ChatID, text, buttons)
		return err
	}
	return s.notOwned(ctx, user.ChatID)
}

func (s *Service) beginRename(ctx context.Context, user User, peerID string, messageID int) error {
	owner, err := s.store.Ownership(ctx, user.TelegramUserID, peerID)
	if err != nil {
		return s.notOwned(ctx, user.ChatID)
	}
	pending := pendingRename{PeerID: peerID, RelayID: owner.RelayID, Protocol: owner.Protocol, Premium: owner.Premium, MessageID: messageID}
	text, buttons := renamePrompt(peerID, "")
	if messageID > 0 {
		if err := s.bot.EditHTMLMessageWithButtons(ctx, user.ChatID, messageID, text, buttons); err != nil {
			return err
		}
	} else {
		messageID, err = s.bot.SendHTMLMessage(ctx, user.ChatID, text, buttons)
		if err != nil {
			return err
		}
		pending.MessageID = messageID
	}
	s.setPendingRename(user.TelegramUserID, pending)
	return nil
}

func (s *Service) renameTunnel(ctx context.Context, user User, pending pendingRename, name string) error {
	peer, err := s.wg.RenamePeerForVPNBot(ctx, pending.RelayID, pending.PeerID, user.TelegramUserID, name)
	if err != nil {
		var domainErr *workout.Error
		if !errors.As(err, &domainErr) {
			return err
		}
		switch domainErr.Status {
		case http.StatusBadRequest:
			return s.editRenamePrompt(ctx, user.ChatID, pending, "Название должно содержать от 1 до 120 символов и помещаться в одну строку.")
		case http.StatusConflict:
			if domainErr.Message == "Peer name already exists" {
				return s.editRenamePrompt(ctx, user.ChatID, pending, "Туннель с таким названием уже существует. Попробуй другое.")
			}
			s.clearPendingRename(user.TelegramUserID)
			_, sendErr := s.bot.SendHTMLMessage(ctx, user.ChatID, "Доступ к VPN изменился. Переименование отменено.", "Обновить:vpn:home")
			return sendErr
		case http.StatusNotFound:
			s.clearPendingRename(user.TelegramUserID)
			return s.notOwned(ctx, user.ChatID)
		default:
			return err
		}
	}
	s.clearPendingRename(user.TelegramUserID)
	text, buttons := peerCard(peer, pending.Protocol, pending.Premium, user.PremiumAllowed)
	if pending.MessageID > 0 {
		return s.bot.EditHTMLMessageWithButtons(ctx, user.ChatID, pending.MessageID, text, buttons)
	}
	_, err = s.bot.SendHTMLMessage(ctx, user.ChatID, text, buttons)
	return err
}

func (s *Service) editRenamePrompt(ctx context.Context, chatID int64, pending pendingRename, validationMessage string) error {
	text, buttons := renamePrompt(pending.PeerID, validationMessage)
	if pending.MessageID > 0 {
		return s.bot.EditHTMLMessageWithButtons(ctx, chatID, pending.MessageID, text, buttons)
	}
	_, err := s.bot.SendHTMLMessage(ctx, chatID, text, buttons)
	return err
}

func (s *Service) pendingRename(userID int64) (pendingRename, bool) {
	s.renameMu.Lock()
	defer s.renameMu.Unlock()
	pending, ok := s.pendingRenames[userID]
	return pending, ok
}

func (s *Service) setPendingRename(userID int64, pending pendingRename) {
	s.renameMu.Lock()
	s.pendingRenames[userID] = pending
	s.renameMu.Unlock()
}

func (s *Service) clearPendingRename(userID int64) {
	s.renameMu.Lock()
	delete(s.pendingRenames, userID)
	s.renameMu.Unlock()
}

func peerCard(peer wireguard.Peer, protocol string, premium, allowed bool) (string, string) {
	handshake := "ещё не подключался"
	if peer.LatestHandshakeAt != nil {
		handshake = peer.LatestHandshakeAt.Local().Format("02.01 15:04")
	}
	text := fmt.Sprintf("<b>%s</b>\nПротокол: %s\nIP: <code>%s</code>\nСтатус: <code>%s</code>\nПоследнее подключение: %s", html.EscapeString(peer.Name), profileLabel(protocol, premium && allowed), html.EscapeString(peer.AssignedIP), enabledLabel(peer.Enabled), handshake)
	buttons := fmt.Sprintf("Скачать .conf:vpn:config:%[1]s,QR-код:vpn:qr:%[1]s;Переименовать:vpn:rename:%[1]s,Статистика:vpn:stats:%[1]s;Перевыпустить:vpn:reissue-confirm:%[1]s,Удалить:vpn:delete-confirm:%[1]s;Мои устройства:vpn:list", peer.ID)
	if premium && !allowed {
		buttons = fmt.Sprintf("Переименовать:vpn:rename:%[1]s,Статистика:vpn:stats:%[1]s;Удалить:vpn:delete-confirm:%[1]s;Мои устройства:vpn:list", peer.ID)
	}
	return text, buttons
}

func renamePrompt(peerID, validationMessage string) (string, string) {
	text := "<b>Новое название туннеля</b>\nОтправь новое название одним сообщением — до 120 символов, без переноса строк."
	if validationMessage != "" {
		text += "\n\n" + html.EscapeString(validationMessage)
	}
	return text, fmt.Sprintf("Отмена:vpn:rename-cancel:%s", peerID)
}

func (s *Service) sendConfig(ctx context.Context, user User, peerID string) error {
	details := map[string]any{"format": "conf"}
	owner, eventID, err := s.beginApprovedDelivery(ctx, user.TelegramUserID, peerID, "conf")
	if errors.Is(err, ErrAccessNotApproved) {
		_, sendErr := s.bot.SendHTMLMessage(ctx, user.ChatID, "Доступ был отозван до выдачи конфигурации.", "Обновить:vpn:home")
		return sendErr
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return s.notOwned(ctx, user.ChatID)
	}
	if err != nil {
		return err
	}
	credentials, err := s.wg.Credentials(ctx, owner.RelayID, peerID)
	if err != nil {
		s.completeEvent(ctx, eventID, "CONFIG_DELIVERY_FAILED", details)
		return err
	}
	if err := s.deliverDocument(ctx, eventID, user, s.profileConfig(credentials, owner), owner.Protocol); err != nil {
		if !errors.Is(err, errTelegramDeliveryUnknown) {
			return err
		}
		slog.WarnContext(ctx, "VPN bot config delivery result is unknown", "peer_id", peerID, "error", err)
		_, _ = s.bot.SendHTMLMessage(ctx, user.ChatID, "Telegram не подтвердил отправку файла. Проверь сообщения выше; если файла нет, запроси его ещё раз.", fmt.Sprintf("Открыть туннель:vpn:peer:%s", peerID))
	}
	return nil
}

func (s *Service) sendQR(ctx context.Context, user User, peerID string) error {
	details := map[string]any{"format": "qr"}
	owner, eventID, err := s.beginApprovedDelivery(ctx, user.TelegramUserID, peerID, "qr")
	if errors.Is(err, ErrAccessNotApproved) {
		_, sendErr := s.bot.SendHTMLMessage(ctx, user.ChatID, "Доступ был отозван до выдачи QR.", "Обновить:vpn:home")
		return sendErr
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return s.notOwned(ctx, user.ChatID)
	}
	if err != nil {
		return err
	}
	credentials, err := s.wg.Credentials(ctx, owner.RelayID, peerID)
	if err != nil {
		s.completeEvent(ctx, eventID, "CONFIG_DELIVERY_FAILED", details)
		return err
	}
	png, err := qrcode.Encode(s.profileConfig(credentials, owner).ClientConfig, qrcode.Medium, 768)
	if err != nil {
		s.completeEvent(ctx, eventID, "CONFIG_DELIVERY_FAILED", details)
		return err
	}
	if err := s.deliverPhoto(ctx, eventID, user, png, owner.Protocol); err != nil {
		if !errors.Is(err, errTelegramDeliveryUnknown) {
			return err
		}
		slog.WarnContext(ctx, "VPN bot QR delivery result is unknown", "peer_id", peerID, "error", err)
		_, _ = s.bot.SendHTMLMessage(ctx, user.ChatID, "Telegram не подтвердил отправку QR. Проверь сообщения выше; если QR нет, запроси его ещё раз.", fmt.Sprintf("Открыть туннель:vpn:peer:%s", peerID))
	}
	return nil
}

func (s *Service) sendStats(ctx context.Context, user User, peerID string) error {
	owner, err := s.store.Ownership(ctx, user.TelegramUserID, peerID)
	if err != nil {
		return s.notOwned(ctx, user.ChatID)
	}
	metrics, err := s.wg.Metrics(ctx, owner.RelayID, peerID, "MONTH")
	if err != nil {
		return err
	}
	total := metrics.Summary.DownloadBytes + metrics.Summary.UploadBytes
	text := fmt.Sprintf("<b>Трафик за 30 дней</b>\nСкачано: <code>%s</code>\nОтправлено: <code>%s</code>\nВсего: <code>%s</code>", formatBytes(metrics.Summary.DownloadBytes), formatBytes(metrics.Summary.UploadBytes), formatBytes(total))
	_, err = s.bot.SendHTMLMessage(ctx, user.ChatID, text, fmt.Sprintf("Назад:vpn:peer:%s", peerID))
	return err
}

func (s *Service) confirmReissue(ctx context.Context, user User, peerID string) error {
	if owner, err := s.store.Ownership(ctx, user.TelegramUserID, peerID); err != nil || (owner.Premium && !user.PremiumAllowed) {
		return s.notOwned(ctx, user.ChatID)
	}
	text := "<b>Перевыпустить туннель?</b>\nСтарый QR и файл перестанут работать после синхронизации сервера."
	buttons := fmt.Sprintf("♻️ Перевыпустить:vpn:reissue:%s;Отмена:vpn:peer:%s", peerID, peerID)
	_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, text, buttons)
	return err
}

func (s *Service) reissue(ctx context.Context, user User, peerID string) error {
	owner, err := s.store.Ownership(ctx, user.TelegramUserID, peerID)
	if err != nil {
		return s.notOwned(ctx, user.ChatID)
	}
	if owner.Premium && !user.PremiumAllowed {
		return s.notOwned(ctx, user.ChatID)
	}
	credentials, err := s.wg.ReissuePeerCredentialsForVPNBot(ctx, owner.RelayID, peerID, user.TelegramUserID)
	if err != nil {
		return err
	}
	if _, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Туннель перевыпущен. Отправляю новый QR и файл.", ""); err != nil {
		slog.WarnContext(ctx, "VPN bot reissue confirmation message failed", "peer_id", peerID, "error", err)
	}
	return s.deliverCredentials(ctx, user, s.profileConfig(credentials, owner), owner.Protocol)
}

func (s *Service) confirmDelete(ctx context.Context, user User, peerID string) error {
	if _, err := s.store.Ownership(ctx, user.TelegramUserID, peerID); err != nil {
		return s.notOwned(ctx, user.ChatID)
	}
	text := "<b>Удалить туннель?</b>\nПодключение перестанет работать. Это действие нельзя отменить."
	buttons := fmt.Sprintf("🗑 Удалить:vpn:delete:%s;Отмена:vpn:peer:%s", peerID, peerID)
	_, err := s.bot.SendHTMLMessage(ctx, user.ChatID, text, buttons)
	return err
}

func (s *Service) deleteTunnel(ctx context.Context, user User, peerID string) error {
	owner, err := s.store.Ownership(ctx, user.TelegramUserID, peerID)
	if err != nil {
		return s.notOwned(ctx, user.ChatID)
	}
	peer, err := s.wg.DeletePeerForVPNBot(ctx, owner.RelayID, peerID, user.TelegramUserID)
	if err != nil {
		return err
	}
	if _, err := s.bot.SendHTMLMessage(ctx, user.ChatID, "Туннель удалён.", "Мои устройства:vpn:list,Создать новый:vpn:create"); err != nil {
		slog.WarnContext(ctx, "VPN bot delete confirmation message failed after commit", "peer_id", peerID, "error", err)
	}
	s.notifyAdminsOfTunnelMutation(ctx, user, peer, "удалён")
	return nil
}

func (s *Service) notifyAdminsOfTunnelMutation(ctx context.Context, user User, peer wireguard.Peer, action string) {
	name := strings.TrimSpace(peer.Name)
	if name == "" {
		name = "Без названия"
	}
	text := fmt.Sprintf("<b>Туннель %s</b>\nПользователь: %s\nTelegram ID: <code>%d</code>\nТуннель: %s\nID: <code>%s</code>", action, userLabel(user), user.TelegramUserID, html.EscapeString(name), html.EscapeString(peer.ID))
	buttons := fmt.Sprintf("Открыть пользователя:vpn:admin:user:%d", user.TelegramUserID)
	for _, adminID := range s.adminRecipients(user.TelegramUserID) {
		if adminID == user.TelegramUserID {
			continue
		}
		if _, err := s.bot.SendHTMLMessage(ctx, adminID, text, buttons); err != nil {
			slog.WarnContext(ctx, "VPN bot tunnel mutation notification failed", "admin_id", adminID, "peer_id", peer.ID, "action", action, "error", err)
		}
	}
}

func (s *Service) adminRecipients(userID int64) []int64 {
	if adminID, ok := s.previewAdmin(userID); ok {
		return []int64{adminID}
	}
	result := make([]int64, 0, len(s.admins))
	for adminID := range s.admins {
		result = append(result, adminID)
	}
	return result
}

func (s *Service) deliverCredentials(ctx context.Context, user User, credentials wireguard.PeerCredentials, protocol string) error {
	png, err := qrcode.Encode(credentials.ClientConfig, qrcode.Medium, 768)
	qrDelivered := false
	var deliveryErrors []error
	if err != nil {
		slog.ErrorContext(ctx, "VPN bot QR encoding failed after tunnel mutation", "peer_id", credentials.Peer.ID, "error", err)
	} else {
		_, eventID, beginErr := s.beginApprovedDelivery(ctx, user.TelegramUserID, credentials.Peer.ID, "qr")
		if beginErr != nil {
			deliveryErrors = append(deliveryErrors, beginErr)
			slog.ErrorContext(ctx, "VPN bot QR delivery authorization failed after tunnel mutation", "peer_id", credentials.Peer.ID, "error", beginErr)
		} else if sendErr := s.deliverPhoto(ctx, eventID, user, png, protocol); sendErr != nil {
			slog.ErrorContext(ctx, "VPN bot QR delivery failed after tunnel mutation", "peer_id", credentials.Peer.ID, "error", sendErr)
		} else {
			qrDelivered = true
		}
	}
	documentDelivered := false
	_, eventID, beginErr := s.beginApprovedDelivery(ctx, user.TelegramUserID, credentials.Peer.ID, "conf")
	if beginErr != nil {
		deliveryErrors = append(deliveryErrors, beginErr)
		slog.ErrorContext(ctx, "VPN bot config delivery authorization failed after tunnel mutation", "peer_id", credentials.Peer.ID, "error", beginErr)
	} else if sendErr := s.deliverDocument(ctx, eventID, user, credentials, protocol); sendErr != nil {
		slog.ErrorContext(ctx, "VPN bot config file delivery failed after tunnel mutation", "peer_id", credentials.Peer.ID, "error", sendErr)
	} else {
		documentDelivered = true
	}
	if !qrDelivered || !documentDelivered {
		message := "Файл .conf отправлен, но QR сейчас отправить не удалось."
		buttons := fmt.Sprintf("Открыть туннель:vpn:peer:%s", credentials.Peer.ID)
		if qrDelivered {
			message = "QR уже отправлен, но файл .conf сейчас отправить не удалось."
		} else if !documentDelivered {
			message = "Туннель готов, но Telegram сейчас не принял QR и файл. Их можно запросить позже в меню туннеля."
			if errorsContain(deliveryErrors, ErrAccessNotApproved) {
				message = "Туннель готов, но доступ был отозван до выдачи конфигурации. Обнови меню."
				buttons = "Обновить:vpn:home"
			} else if errorsContain(deliveryErrors, pgx.ErrNoRows) {
				message = "Туннель готов, но больше не привязан к аккаунту. Обнови список туннелей."
				buttons = "Мои устройства:vpn:list"
			} else if hasNonDeliveryError(deliveryErrors) {
				message = "Туннель готов, но временная ошибка проверки доступа помешала отправить QR и файл. Их можно запросить позже."
			}
		}
		_, _ = s.bot.SendHTMLMessage(ctx, user.ChatID, message, buttons)
		return nil
	}
	if err := s.sendHelp(ctx, user.ChatID, protocol); err != nil {
		slog.WarnContext(ctx, "VPN bot help delivery failed after credentials were delivered", "peer_id", credentials.Peer.ID, "error", err)
	}
	return nil
}

func errorsContain(values []error, target error) bool {
	for _, value := range values {
		if errors.Is(value, target) {
			return true
		}
	}
	return false
}

func hasNonDeliveryError(values []error) bool {
	for _, value := range values {
		if !errors.Is(value, errTelegramDeliveryUnknown) {
			return true
		}
	}
	return false
}

func (s *Service) deliverPhoto(ctx context.Context, eventID string, user User, png []byte, protocol string) error {
	details := map[string]any{"format": "qr"}
	caption := "Отсканируй QR в приложении " + protocolLabel(protocol) + ". Код содержит приватный ключ."
	if err := s.bot.SendPhoto(ctx, user.ChatID, png, caption); err != nil {
		s.completeEvent(ctx, eventID, "CONFIG_DELIVERY_UNKNOWN", details)
		return errors.Join(errTelegramDeliveryUnknown, err)
	}
	s.completeEvent(ctx, eventID, "CONFIG_DELIVERED", details)
	return nil
}

func (s *Service) deliverDocument(ctx context.Context, eventID string, user User, credentials wireguard.PeerCredentials, protocol string) error {
	details := map[string]any{"format": "conf"}
	caption := "Импортируй файл в приложение " + protocolLabel(protocol) + ". Файл содержит приватный ключ."
	if err := s.bot.SendDocument(ctx, user.ChatID, []byte(credentials.ClientConfig), credentials.FileName, "text/plain", caption); err != nil {
		s.completeEvent(ctx, eventID, "CONFIG_DELIVERY_UNKNOWN", details)
		return errors.Join(errTelegramDeliveryUnknown, err)
	}
	s.completeEvent(ctx, eventID, "CONFIG_DELIVERED", details)
	return nil
}

func (s *Service) ownedPeers(ctx context.Context, telegramUserID int64) ([]PeerOwnership, map[string]wireguard.Peer, error) {
	owned, err := s.store.OwnedPeers(ctx, telegramUserID)
	if err != nil {
		return nil, nil, err
	}
	byRelay := map[string][]PeerOwnership{}
	for _, owner := range owned {
		byRelay[owner.RelayID] = append(byRelay[owner.RelayID], owner)
	}
	result := map[string]wireguard.Peer{}
	for relayID := range byRelay {
		peers, err := s.wg.ListPeers(ctx, relayID, "MONTH")
		if err != nil {
			return nil, nil, err
		}
		for _, peer := range peers {
			result[peer.ID] = peer
		}
	}
	return owned, result, nil
}

func (s *Service) dispatchAdmin(ctx context.Context, message telegram.InboundMessage, text string) error {
	_, renamePending := s.pendingRename(message.UserID)
	if adminTunnelCommand(text) || (renamePending && !message.Callback && !strings.HasPrefix(text, "/")) {
		user, err := s.store.EnsureAdmin(ctx, identityFrom(message))
		if err != nil {
			return err
		}
		return s.dispatchApproved(ctx, user, message, text)
	}
	if renamePending {
		s.clearPendingRename(message.UserID)
	}
	switch {
	case text == "/admin", text == "/menu", text == "vpn:home", text == "vpn:admin:home":
		owned, err := s.store.OwnedPeers(ctx, message.UserID)
		if err != nil {
			return err
		}
		title := fmt.Sprintf("<b>VPN · меню администратора</b>\nМои туннели: <code>%d · без лимита</code>", len(owned))
		rows := []string{"➕ Новый туннель:vpn:create", "Мои устройства:vpn:list"}
		if s.config.PremiumHost != "" {
			rows = append(rows, selfAccessButton)
		}
		rows = append(rows, "Все пользователи:vpn:admin:users,Новые заявки:vpn:admin:pending", "Справка и проверка:vpn:admin:more")
		_, err = s.bot.SendHTMLMessage(ctx, message.ChatID, title, strings.Join(rows, ";"))
		return err
	case text == "vpn:admin:self" && message.Callback && s.config.PremiumHost != "":
		if _, err := s.store.EnsureAdmin(ctx, identityFrom(message)); err != nil {
			return err
		}
		return s.sendAdminUser(ctx, message.ChatID, 0, message.UserID)
	case text == "vpn:admin:more":
		_, err := s.bot.SendHTMLMessage(ctx, message.ChatID, "<b>Справка и проверка</b>", "Как подключить VPN:vpn:help;Проверить как новичок:vpn:admin:preview;Главное меню:vpn:admin:home")
		return err
	case text == "/preview", text == "vpn:admin:preview":
		s.clearPendingRename(message.UserID)
		previewUserID, err := previewUserID(message.UserID)
		if err != nil {
			return err
		}
		if err := s.resetPreviewUser(ctx, message.UserID, previewUserID); err != nil {
			return err
		}
		s.setNewUserPreview(message.UserID, previewUserID)
		_, err = s.bot.SendHTMLMessage(ctx, message.ChatID, "<b>Полная проверка нового пользователя</b>\nПройди настоящий цикл: заявка → админское одобрение → создание туннеля → QR и файл. Все сообщения придут в этот чат.\n\nКоманда /admin выйдет из проверки и удалит созданные в ней тестовые туннели.", "Начать как новичок:vpn:preview:start;Выйти из проверки:vpn:preview:exit")
		return err
	case text == "vpn:admin:pending":
		return s.sendAdminUsers(ctx, message.ChatID, true)
	case text == "vpn:admin:users":
		return s.sendAdminUsers(ctx, message.ChatID, false)
	case strings.HasPrefix(text, "vpn:admin:user:"):
		return s.sendAdminUser(ctx, message.ChatID, 0, parseID(strings.TrimPrefix(text, "vpn:admin:user:")))
	case message.Callback && strings.HasPrefix(text, "vpn:admin:approve:"):
		userID, expected, revision, ok := parseAdminDecision(strings.TrimPrefix(text, "vpn:admin:approve:"))
		if !ok {
			return s.sendAdminUsers(ctx, message.ChatID, false)
		}
		return s.adminSetStatus(ctx, message, userID, expected, revision, StatusApproved)
	case message.Callback && strings.HasPrefix(text, "vpn:admin:reject:"):
		userID, expected, revision, ok := parseAdminDecision(strings.TrimPrefix(text, "vpn:admin:reject:"))
		if !ok {
			return s.sendAdminUsers(ctx, message.ChatID, false)
		}
		return s.adminSetStatus(ctx, message, userID, expected, revision, StatusRejected)
	case message.Callback && strings.HasPrefix(text, "vpn:admin:block:"):
		userID, expected, revision, ok := parseAdminDecision(strings.TrimPrefix(text, "vpn:admin:block:"))
		if !ok {
			return s.sendAdminUsers(ctx, message.ChatID, false)
		}
		return s.adminSetStatus(ctx, message, userID, expected, revision, StatusBlocked)
	case s.config.PremiumHost != "" && message.Callback && (strings.HasPrefix(text, "vpn:admin:grant:") || strings.HasPrefix(text, "vpn:admin:revoke:")):
		_, value, _ := strings.Cut(strings.TrimPrefix(text, "vpn:admin:"), ":")
		id, status, revision, ok := parseAdminDecision(value)
		if !ok || status != StatusApproved || (s.admins[id] && id != message.UserID) {
			return s.sendAdminUsers(ctx, message.ChatID, false)
		}
		lock := s.issuanceLock(id)
		lock.Lock()
		defer lock.Unlock()
		allowed := strings.HasPrefix(text, "vpn:admin:grant:")
		if _, err := s.store.SetPremiumIf(ctx, id, message.UserID, revision, allowed); err != nil && !errors.Is(err, ErrStaleDecision) {
			return err
		}
		return s.sendAdminUser(ctx, message.ChatID, message.MessageID, id)
	case message.Callback && strings.HasPrefix(text, "vpn:admin:limit:"):
		userID, limit, revision, ok := parseAdminLimit(strings.TrimPrefix(text, "vpn:admin:limit:"))
		if !ok {
			return s.sendAdminUsers(ctx, message.ChatID, false)
		}
		return s.adminSetLimit(ctx, message, userID, limit, revision)
	default:
		_, err := s.bot.SendHTMLMessage(ctx, message.ChatID, "Используй кнопки админ-меню — свободный текст ничего не меняет.", "Админ-меню:vpn:admin:home")
		return err
	}
}

func (s *Service) sendAdminUsers(ctx context.Context, chatID int64, pendingOnly bool) error {
	users, err := s.store.ListUsers(ctx, 100)
	if err != nil {
		return err
	}
	rows := make([]string, 0)
	for _, user := range users {
		if isPreviewUserID(user.TelegramUserID) {
			continue
		}
		if pendingOnly && user.Status != StatusPending {
			continue
		}
		label := fmt.Sprintf("%s · %s", buttonText(displayName(user.Identity)), statusLabel(user.Status))
		if user.Status == StatusApproved && user.PremiumAllowed && s.config.PremiumHost != "" {
			label = "☑ Яндекс Cloud · " + label
		}
		rows = append(rows, fmt.Sprintf("%s:vpn:admin:user:%d", label, user.TelegramUserID))
	}
	count := len(rows)
	title := "Все пользователи"
	if pendingOnly {
		title = "Новые заявки"
		rows = append(rows, "Все пользователи:vpn:admin:users")
	} else {
		rows = append(rows, "Новые заявки:vpn:admin:pending")
	}
	rows = append(rows, "Главное меню:vpn:admin:home")
	text := fmt.Sprintf("<b>%s</b> · %d", title, count)
	if pendingOnly && count == 0 {
		text = "<b>Новые заявки</b>\nПока никто не ждёт одобрения."
	}
	_, err = s.bot.SendHTMLMessage(ctx, chatID, text, strings.Join(rows, ";"))
	return err
}

func (s *Service) sendAdminUser(ctx context.Context, chatID int64, messageID int, userID int64) error {
	if userID <= 0 {
		return nil
	}
	user, err := s.store.User(ctx, userID)
	if err != nil {
		return err
	}
	owned, err := s.store.OwnedPeers(ctx, userID)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("<b>%s</b>\nID: <code>%d</code>\nСтатус: <code>%s</code>\nТуннели: <code>%s</code>", userLabel(user), user.TelegramUserID, statusLabel(user.Status), s.tunnelCountLabel(user, len(owned)))
	rows := []string{}
	if user.Status == StatusApproved && s.config.PremiumHost != "" && (!s.admins[userID] || userID == chatID) {
		action, label, state := "grant", "Разрешить Яндекс Cloud", "выкл."
		if user.PremiumAllowed {
			action, label, state = "revoke", "Запретить Яндекс Cloud", "вкл."
		}
		text += "\nЯндекс Cloud (Premium) · <b>" + state + "</b>\nМожно создавать туннели и получать ключи, пока доступ включён. Если его отключить, установленные туннели продолжат работать."
		if userID == chatID && user.PremiumAllowed {
			rows = append(rows, "➕ Новый туннель:vpn:create")
		}
		rows = append(rows, label+":"+adminDecisionCallback(action, userID, user.Status, user.AccessRevision))
	}
	if !s.admins[userID] {
		if user.Status != StatusApproved {
			rows = append(rows, fmt.Sprintf("✅ Одобрить:%s", adminDecisionCallback("approve", userID, user.Status, user.AccessRevision)))
		}
		if user.Status == StatusPending {
			rows = append(rows, fmt.Sprintf("❌ Отклонить:%s", adminDecisionCallback("reject", userID, user.Status, user.AccessRevision)))
		}
		if user.Status != StatusBlocked {
			rows = append(rows, fmt.Sprintf("⛔ Заблокировать:%s", adminDecisionCallback("block", userID, user.Status, user.AccessRevision)))
		}
		rows = append(rows, fmt.Sprintf("Лимит 1:%s,Лимит 2:%s;Лимит 3:%s,Лимит 5:%s",
			adminLimitCallback(userID, 1, user.AccessRevision),
			adminLimitCallback(userID, 2, user.AccessRevision),
			adminLimitCallback(userID, 3, user.AccessRevision),
			adminLimitCallback(userID, 5, user.AccessRevision)))
	}
	rows = append(rows, "Все пользователи:vpn:admin:users", "Главное меню:vpn:admin:home")
	if messageID > 0 {
		return s.bot.EditHTMLMessageWithButtons(ctx, chatID, messageID, text, strings.Join(rows, ";"))
	}
	_, err = s.bot.SendHTMLMessage(ctx, chatID, text, strings.Join(rows, ";"))
	return err
}

func (s *Service) adminSetStatus(ctx context.Context, inbound telegram.InboundMessage, userID int64, expected Status, expectedRevision int64, status Status) error {
	if userID <= 0 {
		return nil
	}
	adminID := inbound.UserID
	if s.admins[userID] {
		// Configured administrators are the bot trust boundary: their own VPN
		// access is always approved and unlimited, so crafted callbacks must not
		// be able to block or downgrade them.
		return s.sendAdminUser(ctx, inbound.ChatID, inbound.MessageID, userID)
	}
	user, err := s.store.SetStatusIf(ctx, userID, adminID, expected, expectedRevision, status)
	if errors.Is(err, ErrStaleDecision) {
		return s.sendAdminUser(ctx, inbound.ChatID, inbound.MessageID, userID)
	}
	if err != nil {
		return err
	}
	message := "Заявка отклонена."
	buttons := "Отправить новую заявку:vpn:request"
	if status == StatusApproved {
		message = "<b>Доступ к VPN одобрен</b>\nТеперь можно создать туннель."
		buttons = "Открыть меню:vpn:home"
	} else if status == StatusBlocked {
		message = "Доступ к VPN-боту заблокирован администратором."
		buttons = ""
	}
	if _, sendErr := s.bot.SendHTMLMessage(ctx, user.ChatID, message, buttons); sendErr != nil {
		slog.ErrorContext(ctx, "VPN bot user status notification failed after commit", "user_id", userID, "status", status, "error", sendErr)
		_, _ = s.bot.SendHTMLMessage(ctx, adminID, "Статус применён, но уведомить пользователя не удалось.", "")
	}
	if err := s.sendAdminUser(ctx, inbound.ChatID, inbound.MessageID, userID); err != nil {
		slog.WarnContext(ctx, "VPN bot admin status refresh failed after commit", "user_id", userID, "error", err)
	}
	return nil
}

func (s *Service) adminSetLimit(ctx context.Context, inbound telegram.InboundMessage, userID int64, limit int, expectedRevision int64) error {
	if userID <= 0 {
		return nil
	}
	adminID := inbound.UserID
	if s.admins[userID] {
		return s.sendAdminUser(ctx, inbound.ChatID, inbound.MessageID, userID)
	}
	if _, err := s.store.SetPeerLimitIf(ctx, userID, adminID, expectedRevision, limit); errors.Is(err, ErrStaleDecision) {
		return s.sendAdminUser(ctx, inbound.ChatID, inbound.MessageID, userID)
	} else if err != nil {
		return err
	}
	if err := s.sendAdminUser(ctx, inbound.ChatID, inbound.MessageID, userID); err != nil {
		slog.WarnContext(ctx, "VPN bot admin limit refresh failed after commit", "user_id", userID, "limit", limit, "error", err)
	}
	return nil
}

func (s *Service) notOwned(ctx context.Context, chatID int64) error {
	_, err := s.bot.SendHTMLMessage(ctx, chatID, "Туннель не найден или принадлежит другому пользователю.", "Мои устройства:vpn:list")
	return err
}

func (s *Service) tunnelCountLabel(user User, count int) string {
	if s.admins[user.TelegramUserID] {
		return fmt.Sprintf("%d · без лимита", count)
	}
	return fmt.Sprintf("%d из %d", count, user.PeerLimit)
}

func adminTunnelCommand(text string) bool {
	switch text {
	case "/tunnels", "/help", "vpn:list", "vpn:create", "vpn:help":
		return true
	}
	for _, prefix := range []string{
		"vpn:create:", "vpn:peer:", "vpn:config:", "vpn:qr:", "vpn:stats:",
		"vpn:rename:", "vpn:rename-cancel:",
		"vpn:reissue-confirm:", "vpn:reissue:", "vpn:delete-confirm:", "vpn:delete:",
	} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func (s *Service) beginApprovedDelivery(ctx context.Context, telegramUserID int64, peerID, format string) (PeerOwnership, string, error) {
	auditCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.store.BeginApprovedDelivery(auditCtx, telegramUserID, peerID, format)
}

func (s *Service) completeEvent(ctx context.Context, eventID, action string, details map[string]any) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.CompleteEvent(auditCtx, eventID, action, details); err != nil {
		slog.ErrorContext(ctx, "VPN bot audit completion failed; durable attempted event remains", "event_id", eventID, "action", action, "error", err)
	}
}

func identityFrom(message telegram.InboundMessage) Identity {
	name := strings.TrimSpace(strings.Join([]string{message.FirstName, message.LastName}, " "))
	if name == "" {
		name = strings.TrimSpace(message.Username)
	}
	if name == "" {
		name = fmt.Sprintf("Telegram %d", message.UserID)
	}
	return Identity{TelegramUserID: message.UserID, ChatID: message.ChatID, Username: message.Username, DisplayName: name}
}

func displayName(identity Identity) string {
	if value := strings.TrimSpace(identity.DisplayName); value != "" {
		return value
	}
	if value := strings.TrimSpace(identity.Username); value != "" {
		return "@" + value
	}
	return fmt.Sprintf("Telegram %d", identity.TelegramUserID)
}

func userLabel(user User) string {
	label := html.EscapeString(displayName(user.Identity))
	if username := strings.TrimSpace(user.Username); username != "" {
		label += " (@" + html.EscapeString(username) + ")"
	}
	return label
}

func enabledLabel(enabled bool) string {
	if enabled {
		return "активен"
	}
	return "отключён"
}

func statusLabel(status Status) string {
	switch status {
	case StatusPending:
		return "ожидает"
	case StatusApproved:
		return "одобрен"
	case StatusRejected:
		return "отклонён"
	case StatusBlocked:
		return "заблокирован"
	default:
		return string(status)
	}
}

func buttonText(value string) string {
	value = strings.NewReplacer(":", " ", ",", " ", ";", " ", "\n", " ").Replace(strings.TrimSpace(value))
	if len([]rune(value)) > 36 {
		value = string([]rune(value)[:36]) + "…"
	}
	return value
}

func normalizeCommand(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "/") {
		if space := strings.IndexByte(value, ' '); space >= 0 {
			value = value[:space]
		}
		if at := strings.IndexByte(value, '@'); at >= 0 {
			value = value[:at]
		}
	}
	return value
}

func parseID(value string) int64 {
	id, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return id
}

func adminDecisionCallback(action string, userID int64, expected Status, revision int64) string {
	return fmt.Sprintf("vpn:admin:%s:%d:%s:%s", action, userID, statusCode(expected), strconv.FormatInt(revision, 36))
}

func adminLimitCallback(userID int64, limit int, revision int64) string {
	return fmt.Sprintf("vpn:admin:limit:%d:%d:%s", userID, limit, strconv.FormatInt(revision, 36))
}

func parseAdminLimit(value string) (int64, int, int64, bool) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	userID := parseID(parts[0])
	limit, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	revision, revisionErr := strconv.ParseInt(strings.TrimSpace(parts[2]), 36, 64)
	if userID <= 0 || err != nil || revisionErr != nil || revision <= 0 || limit < 1 || limit > 10 {
		return 0, 0, 0, false
	}
	return userID, limit, revision, true
}

func parseAdminDecision(value string) (int64, Status, int64, bool) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return 0, "", 0, false
	}
	userID := parseID(parts[0])
	expected, ok := parseStatusCode(parts[1])
	revision, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 36, 64)
	if userID <= 0 || !ok || err != nil || revision <= 0 {
		return 0, "", 0, false
	}
	return userID, expected, revision, true
}

func statusCode(status Status) string {
	switch status {
	case StatusPending:
		return "P"
	case StatusApproved:
		return "A"
	case StatusRejected:
		return "R"
	case StatusBlocked:
		return "B"
	default:
		return ""
	}
}

func parseStatusCode(value string) (Status, bool) {
	switch strings.TrimSpace(value) {
	case "P":
		return StatusPending, true
	case "A":
		return StatusApproved, true
	case "R":
		return StatusRejected, true
	case "B":
		return StatusBlocked, true
	default:
		return "", false
	}
}

func formatBytes(value int64) string {
	if value < 0 {
		value = 0
	}
	const gb = 1_000_000_000
	if value < gb {
		return fmt.Sprintf("%.1f МБ", float64(value)/1_000_000)
	}
	return fmt.Sprintf("%.2f ГБ", float64(value)/gb)
}
