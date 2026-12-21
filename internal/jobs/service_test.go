package jobs

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexey-va/my-utils-api/internal/telegram"
)

func TestCalendarAndNotificationTimes(t *testing.T) {
	t.Parallel()
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	saturday := time.Date(2026, 10, 24, 12, 0, 0, 0, berlin)
	if got := NextSaturdayNoon(saturday.Add(-time.Second)); !got.Equal(saturday) {
		t.Fatalf("before noon: %s", got)
	}
	if got := NextSaturdayNoon(saturday); got.Sub(saturday) != 169*time.Hour || got.Hour() != 12 {
		t.Fatalf("fall DST: %s", got)
	}
	evening := time.Date(2026, 10, 24, 20, 17, 0, 0, berlin)
	if got := nextEvening(evening, 20*60+17); got.Sub(evening) != 25*time.Hour || got.Minute() != 17 {
		t.Fatalf("fall DST: %s", got)
	}

	for _, raw := range []string{"2026-09-17T01:30:00", "2026-09-16T22:30:00Z", "2026-09-17T00:30:00+02:00"} {
		at, err := parseDeliveryTime(raw, "Europe/Moscow")
		if err != nil || !at.Equal(time.Date(2026, 9, 16, 22, 30, 0, 0, time.UTC)) {
			t.Errorf("time %s = %v, %v", raw, at, err)
		}
	}
	if _, err := parseDeliveryTime("tomorrow", "Europe/Moscow"); err == nil {
		t.Error("accepted a non-ISO time")
	}
	if _, err := parseDeliveryTime("2026-09-17T01:30:00", "missing/zone"); err == nil {
		t.Error("accepted an invalid zone")
	}
}

func TestDeliveryRetriesOnlyDefiniteNonDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			err      error
			attempts int
		}{
			{&telegram.APIError{Code: 429}, 3},
			{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, 3},
			{&net.OpError{Op: "proxyconnect", Err: &net.OpError{Op: "dial", Err: context.DeadlineExceeded}}, 3},
			{&net.OpError{Op: "write", Err: context.DeadlineExceeded}, 1},
			{&net.OpError{Op: "read", Err: io.EOF}, 1},
			{io.ErrUnexpectedEOF, 1},
			{&telegram.APIError{Code: 400}, 1},
			{errors.New("response lost"), 1},
		} {
			calls := 0
			err := deliver(context.Background(), func() error { calls++; return tc.err })
			if !errors.Is(err, tc.err) || calls != tc.attempts {
				t.Fatalf("attempts=%d, err=%v", calls, err)
			}
		}
	})
}

func TestDeliveryGraceIsBoundedAndDoesNotExtendTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, shutdown := context.WithCancel(t.Context())
		delivery, release := deliveryContext(parent)
		defer release()
		shutdown()
		synctest.Wait()
		if delivery.Err() != nil {
			t.Fatalf("immediately cancelled in-flight delivery: %v", delivery.Err())
		}
		time.Sleep(deliveryGrace)
		synctest.Wait()
		if delivery.Err() == nil {
			t.Fatal("delivery outlived shutdown grace")
		}

		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		delivery, release = deliveryContext(short)
		defer release()
		time.Sleep(time.Second)
		synctest.Wait()
		if delivery.Err() == nil {
			t.Fatal("extended the normal job timeout")
		}
	})
}
