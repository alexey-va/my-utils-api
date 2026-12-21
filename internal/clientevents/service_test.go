package clientevents

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestParseKeepsOnlyFixedSanitizedFields(t *testing.T) {
	t.Parallel()
	body := `{"clientApp":"my-utils","events":[{"eventId":"event-1","type":"page_view","page":"/?campaign=example","detail":"line1\nline2","viewportWidth":1440,"durationMs":820,"fieldState":"nonempty","value":"password"}]}`
	batch := Parse([]byte(body))
	if batch == nil || batch.ClientApp != "my-utils" || len(batch.Events) != 1 {
		t.Fatalf("batch = %#v", batch)
	}
	event := batch.Events[0]
	if event.Type != "page_view" || event.Page != "/" || event.Detail == nil || *event.Detail != "line1 line2" || event.ViewportWidth == nil || *event.ViewportWidth != 1440 {
		t.Fatalf("event = %#v", event)
	}
}

func TestParseDropsInvalidValues(t *testing.T) {
	t.Parallel()
	batch := Parse([]byte(`{"clientApp":"my-utils","events":[{"type":"contains spaces"},{"type":"ui_error","viewportWidth":999999,"durationMs":-1,"fieldState":"secret"}]}`))
	if batch == nil || len(batch.Events) != 1 || batch.Events[0].ViewportWidth != nil || batch.Events[0].DurationMS != nil || batch.Events[0].FieldState != nil {
		t.Fatalf("batch = %#v", batch)
	}
}

func TestLogBatchRequiresExplicitMyUtils(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, body string
		wantCount  int
	}{
		{name: "workout", body: `{"clientApp":"my-utils","events":[{"type":"page_view","uiMode":"workout"}]}`, wantCount: 1},
		{name: "omitted", body: `{"events":[{"type":"page_view"}]}`},
		{name: "empty", body: `{"clientApp":"","events":[{"type":"page_view"}]}`},
		{name: "null", body: `{"clientApp":null,"events":[{"type":"page_view"}]}`},
		{name: "route", body: `{"clientApp":"route-planner","events":[{"type":"page_view"}]}`},
		{name: "unknown", body: `{"clientApp":"unknown","events":[{"type":"page_view"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&output, nil))
			if got := LogBatch(t.Context(), logger, []byte(test.body), RequestContext{}); got != test.wantCount {
				t.Errorf("logged %d events, want %d", got, test.wantCount)
			}
			if test.wantCount == 0 && output.Len() != 0 {
				t.Errorf("unexpected event log: %s", &output)
			}
			if test.wantCount == 1 && !strings.Contains(output.String(), `"client_app":"my-utils"`) {
				t.Errorf("missing My Utils event log: %s", &output)
			}
		})
	}
}
