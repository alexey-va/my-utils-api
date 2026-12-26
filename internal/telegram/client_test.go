package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestSendHTMLMessageUsesTelegramContract(t *testing.T) {
	t.Parallel()
	var request map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botsecret/sendMessage" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
	}))
	defer server.Close()
	client := NewClient("secret", server.URL, nil)
	id, err := client.SendHTMLMessage(context.Background(), 42, "<b>hi</b>", "One:one,Two:two")
	if err != nil {
		t.Fatal(err)
	}
	if id != 123 || request["parse_mode"] != "HTML" || request["chat_id"].(float64) != 42 {
		t.Fatalf("id=%d request=%#v", id, request)
	}
	markup, ok := request["reply_markup"].(map[string]any)
	if !ok || len(markup["inline_keyboard"].([]any)) != 1 {
		t.Fatalf("markup = %#v", request["reply_markup"])
	}
}

func TestProtectedMessagesUseTelegramContract(t *testing.T) {
	t.Parallel()
	const buttons = "Next:page:2"
	limitHTML := "<b>" + strings.Repeat("я", messageMaxLength-len("<b></b>")) + "</b>"
	for _, test := range []struct {
		name      string
		text      string
		parseMode any
		send      func(*Client, context.Context, int64, string, string) (int, error)
	}{
		{name: "HTML at limit", text: limitHTML, parseMode: "HTML", send: (*Client).SendProtectedHTMLMessage},
		{name: "plain text", text: "<b>Компания & партнёры</b>", send: (*Client).SendProtectedMessage},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newTelegramPayloadTestClient(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/botsecret/sendMessage" {
					t.Fatalf("request = %s %s", r.Method, r.URL.Path)
				}
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if request["text"] != test.text || request["parse_mode"] != test.parseMode ||
					request["chat_id"] != float64(42) || request["protect_content"] != true {
					t.Fatal("sendMessage changed the text, parse mode, chat, or content protection")
				}
				preview, ok := request["link_preview_options"].(map[string]any)
				if !ok || preview["is_disabled"] != true {
					t.Fatalf("link_preview_options = %#v", request["link_preview_options"])
				}
				wantMarkup := map[string]any{"inline_keyboard": []any{[]any{map[string]any{"text": "Next", "callback_data": "page:2"}}}}
				if !reflect.DeepEqual(request["reply_markup"], wantMarkup) {
					t.Fatalf("reply_markup = %#v", request["reply_markup"])
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
			})
			if id, err := test.send(client, context.Background(), 42, test.text, buttons); id != 123 || err != nil {
				t.Fatalf("message ID = %d, error = %v", id, err)
			}
		})
	}
}

func TestSendProtectedDocumentWithButtonsUsesMultipart(t *testing.T) {
	t.Parallel()
	const caption = "<Акт> & приложение"
	client := newTelegramPayloadTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/botsecret/sendDocument" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if r.FormValue("chat_id") != "42" || r.FormValue("protect_content") != "true" || r.FormValue("caption") != caption {
			t.Fatalf("form fields = %#v", r.MultipartForm.Value)
		}
		if _, present := r.MultipartForm.Value["parse_mode"]; present {
			t.Fatal("caption must be plain text")
		}
		var markup inlineMarkup
		if err := json.Unmarshal([]byte(r.FormValue("reply_markup")), &markup); err != nil {
			t.Fatal(err)
		}
		wantRows := [][]InlineButton{{{Text: "Menu", CallbackData: "menu"}}, {{Text: "Back", CallbackData: "back"}}}
		if !reflect.DeepEqual(markup.InlineKeyboard, wantRows) {
			t.Fatalf("reply_markup = %#v", markup)
		}
		file, header, err := r.FormFile("document")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || string(data) != "pdf bytes" || header.Filename != "report.pdf" || header.Header.Get("Content-Type") != "application/pdf" {
			t.Fatalf("file = %s (%s), data = %q, error = %v", header.Filename, header.Header.Get("Content-Type"), data, err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
	})
	if err := client.SendProtectedDocumentWithButtons(context.Background(), 42, []byte("pdf bytes"), "../report.pdf", "application/pdf", caption, "Menu:menu;Back:back"); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedHTMLAndDocumentRejectInvalidPayloadsBeforeRequest(t *testing.T) {
	t.Parallel()
	client := newTelegramPayloadTestClient(func(_ http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected Telegram request: %s %s", r.Method, r.URL.Path)
	})
	ctx := context.Background()
	oversized := "<b>" + strings.Repeat("я", messageMaxLength-len("<b></b>")+1) + "</b>"
	if id, err := client.SendProtectedHTMLMessage(ctx, 42, oversized, ""); id != 0 || err == nil {
		t.Fatalf("oversized HTML returned ID %d and error %v", id, err)
	}
	if id, err := client.SendProtectedHTMLMessage(ctx, 42, "<b>title</b>", "invalid button"); id != 0 || err == nil {
		t.Fatalf("invalid HTML keyboard returned ID %d and error %v", id, err)
	}
	if err := client.SendProtectedDocumentWithButtons(ctx, 42, []byte("pdf bytes"), "report.pdf", "application/pdf", "Caption", "Menu:"+strings.Repeat("я", 33)); err == nil {
		t.Fatal("expected oversized callback data to be rejected")
	}
}

func newTelegramPayloadTestClient(handler http.HandlerFunc) *Client {
	client := NewClient("secret", "https://api.telegram.invalid", nil)
	client.http.Transport = telegramPayloadTestTransport(handler)
	return client
}

type telegramPayloadTestTransport http.HandlerFunc

func (handle telegramPayloadTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	response := httptest.NewRecorder()
	handle(response, request)
	return response.Result(), nil
}

func TestProtectedCredentialDeliverySetsTelegramProtection(t *testing.T) {
	t.Parallel()
	methods := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if r.FormValue("protect_content") != "true" || r.FormValue("chat_id") != "42" {
			t.Fatalf("protected multipart values = %#v", r.MultipartForm.Value)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
	}))
	defer server.Close()
	client := NewClient("secret", server.URL, nil)
	if err := client.SendProtectedPhoto(context.Background(), 42, []byte("png"), "QR"); err != nil {
		t.Fatal(err)
	}
	if err := client.SendProtectedDocument(context.Background(), 42, []byte("conf"), "phone.conf", "text/plain", "Config"); err != nil {
		t.Fatal(err)
	}
	if len(methods) != 2 || methods[0] != "/botsecret/sendPhoto" || methods[1] != "/botsecret/sendDocument" {
		t.Fatalf("methods=%#v", methods)
	}
}

func TestSetMyCommandsForChatUsesTelegramChatScope(t *testing.T) {
	t.Parallel()
	var request map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botsecret/setMyCommands" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()
	client := NewClient("secret", server.URL, nil)
	if err := client.SetMyCommandsForChat(context.Background(), 42, []BotCommand{{Command: "admin", Description: "Admin"}}); err != nil {
		t.Fatal(err)
	}
	scope, ok := request["scope"].(map[string]any)
	if !ok || scope["type"] != "chat" || scope["chat_id"].(float64) != 42 {
		t.Fatalf("scope=%#v", request["scope"])
	}
}

func TestEditHTMLMessageTreatsIdenticalContentAsSuccess(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botsecret/editMessageText" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: message is not modified: specified new message content is exactly the same"}`))
	}))
	defer server.Close()

	client := NewClient("secret", server.URL, nil)
	if err := client.EditHTMLMessage(context.Background(), 42, 123, "⏳ Думаю…"); err != nil {
		t.Fatalf("identical edit must be an idempotent success: %v", err)
	}
}

func TestHTMLEditsWithButtonsUseTelegramContract(t *testing.T) {
	t.Parallel()
	const suffix = `</b> <a href="https://example.com/">Details</a>`
	html := "<b>" + strings.Repeat("я", captionMaxLength-len("<b>"+suffix)) + suffix
	for _, edit := range []struct {
		method string
		field  string
		call   func(*Client, context.Context, int64, int, string, string) error
	}{
		{method: "editMessageText", field: "text", call: (*Client).EditHTMLMessageWithButtons},
		{method: "editMessageCaption", field: "caption", call: (*Client).EditHTMLCaptionWithButtons},
	} {
		for _, keyboard := range []struct {
			name  string
			input string
			rows  []any
		}{
			{
				name:  "with buttons",
				input: "One:one,Two:two",
				rows: []any{[]any{
					map[string]any{"text": "One", "callback_data": "one"},
					map[string]any{"text": "Two", "callback_data": "two"},
				}},
			},
			{name: "remove buttons", rows: []any{}},
		} {
			t.Run(edit.method+"/"+keyboard.name, func(t *testing.T) {
				want := map[string]any{
					"chat_id":      float64(42),
					"message_id":   float64(123),
					edit.field:     html,
					"parse_mode":   "HTML",
					"reply_markup": map[string]any{"inline_keyboard": keyboard.rows},
				}
				if edit.field == "text" {
					want["link_preview_options"] = map[string]any{"is_disabled": true}
				}
				client := newTelegramPayloadTestClient(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/botsecret/"+edit.method {
						t.Fatalf("request = %s %s", r.Method, r.URL.Path)
					}
					var got map[string]any
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("request = %#v, want %#v", got, want)
					}
					_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
				})
				if err := edit.call(client, context.Background(), 42, 123, html, keyboard.input); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestEditHTMLCaptionRejectsInvalidPayloadsBeforeRequest(t *testing.T) {
	t.Parallel()
	client := newTelegramPayloadTestClient(func(_ http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected Telegram request: %s %s", r.Method, r.URL.Path)
	})
	ctx := context.Background()
	oversized := "<b>" + strings.Repeat("я", captionMaxLength-len("<b></b>")+1) + "</b>"
	if err := client.EditHTMLCaptionWithButtons(ctx, 42, 123, oversized, ""); err == nil {
		t.Fatal("expected oversized HTML caption to be rejected")
	}
	if err := client.EditHTMLCaptionWithButtons(ctx, 42, 123, "<b>title</b>", "invalid button"); err == nil {
		t.Fatal("expected invalid keyboard to be rejected")
	}
}

func TestEditHTMLCaptionWithButtonsHandlesTelegramErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		description string
		unchanged   bool
	}{
		{description: "Bad Request: message is not modified: specified new message content is exactly the same", unchanged: true},
		{description: "Bad Request: message to edit not found"},
	} {
		t.Run(test.description, func(t *testing.T) {
			client := newTelegramPayloadTestClient(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": http.StatusBadRequest, "description": test.description})
			})
			err := client.EditHTMLCaptionWithButtons(context.Background(), 42, 123, "<b>Done</b>", "")
			if test.unchanged {
				if err != nil {
					t.Fatalf("identical edit must be an idempotent success: %v", err)
				}
			} else if apiErr, ok := err.(*APIError); !ok || apiErr.Method != "editMessageCaption" || apiErr.Description != test.description {
				t.Fatalf("expected caption edit API error, got %v", err)
			}
		})
	}
}

func TestDownloadFileResolvesTelegramPath(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botsecret/getFile":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"voice-1","file_size":3,"file_path":"voice/file_1.oga"}}`))
		case "/file/botsecret/voice/file_1.oga":
			_, _ = w.Write([]byte{1, 2, 3})
		default:
			t.Fatalf("path = %q", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient("secret", server.URL, nil)
	data, err := client.DownloadFile(context.Background(), "voice-1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string([]byte{1, 2, 3}) {
		t.Fatalf("data = %v", data)
	}
}

func TestDownloadFileRejectsAdvertisedSizeAboveLimit(t *testing.T) {
	t.Parallel()
	fileDownloaded := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botsecret/getFile":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"voice-1","file_size":3,"file_path":"voice/file_1.oga"}}`))
		case "/file/botsecret/voice/file_1.oga":
			fileDownloaded = true
			_, _ = w.Write([]byte{1, 2, 3})
		default:
			t.Fatalf("path = %q", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient("secret", server.URL, nil)
	if _, err := client.DownloadFile(context.Background(), "voice-1", 2); err == nil {
		t.Fatal("expected advertised file-size limit error")
	}
	if fileDownloaded {
		t.Fatal("oversized Telegram file must not be downloaded")
	}
}

func TestParseButtonsRows(t *testing.T) {
	t.Parallel()
	rows, err := ParseButtons("Да:yes,Нет:no;Позже:later")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || len(rows[0]) != 2 || rows[1][0].CallbackData != "later" {
		t.Fatalf("rows = %#v", rows)
	}
	if _, err := ParseButtons("missing separator"); err == nil {
		t.Fatal("expected invalid button error")
	}
}

func TestDerivedFileToken(t *testing.T) {
	t.Parallel()
	if got := FileUploadToken("", "bot-secret"); got != "4984054325ef99682d6a9580018f602e1fca016ff1e6070c339e9637eec037b3" {
		t.Fatalf("token = %q", got)
	}
}

func TestClientUsesConfiguredHTTPProxy(t *testing.T) {
	t.Parallel()
	proxied := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = true
		if r.URL.Host != "api.telegram.invalid" || r.URL.Path != "/botsecret/sendMessage" {
			t.Fatalf("proxied URL = %s", r.URL.String())
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient("secret", "http://api.telegram.invalid", proxyURL)
	if _, err := client.SendHTMLMessage(context.Background(), 42, "test", ""); err != nil {
		t.Fatal(err)
	}
	if !proxied {
		t.Fatal("Telegram request bypassed configured proxy")
	}
}

func TestTelegramAPIErrorsNeverExposeBotToken(t *testing.T) {
	t.Parallel()
	const token = "123456:super-secret-token"
	t.Run("API response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request"}`))
		}))
		defer server.Close()
		assertSafeTelegramError(t, NewClient(token, server.URL, nil))
	})
	t.Run("transport failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		baseURL := server.URL
		server.Close()
		assertSafeTelegramError(t, NewClient(token, baseURL, nil))
	})
}

func assertSafeTelegramError(t *testing.T, client *Client) {
	t.Helper()
	_, err := client.SendHTMLMessage(context.Background(), 42, "test", "")
	if err == nil {
		t.Fatal("expected Telegram API error")
	}
	if strings.Contains(err.Error(), tokenFromClient(client)) || strings.Contains(err.Error(), "/bot") {
		t.Fatalf("Telegram error leaked bot token path: %q", err)
	}
	if !strings.Contains(err.Error(), "sendMessage") {
		t.Fatalf("Telegram error lost operation name: %q", err)
	}
}

func tokenFromClient(client *Client) string { return client.token }
