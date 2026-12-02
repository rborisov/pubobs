package renderstore

import (
	"errors"
	"testing"
	"time"
)

func TestRetryRateLimited_RetriesThenSucceeds(t *testing.T) {
	calls := 0
	err := retryRateLimited(func() {}, func() error {
		calls++
		if calls < 3 {
			return errors.New("Write request rate limit exceeded. Limit is 5 req/sec.")
		}
		return nil
	}, time.Millisecond, 8)
	if err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d, want nil/3", err, calls)
	}
}

func TestRetryRateLimited_DoesNotRetryOtherErrors(t *testing.T) {
	calls := 0
	boom := errors.New("access denied")
	err := retryRateLimited(func() {}, func() error { calls++; return boom }, time.Millisecond, 8)
	if err != boom || calls != 1 {
		t.Fatalf("err=%v calls=%d, want boom/1", err, calls)
	}
}

func TestRetryRateLimited_GivesUp(t *testing.T) {
	calls := 0
	err := retryRateLimited(func() {}, func() error { calls++; return errors.New("rate limit") }, time.Millisecond, 3)
	if err == nil || calls != 3 {
		t.Fatalf("err=%v calls=%d, want error/3", err, calls)
	}
}
