package core

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	adl2 "github.com/Azure/azure-sdk-for-go/services/storage/datalake/2018-11-09/storagedatalake"
	"github.com/Azure/go-autorest/autorest"
)

func TestRenewLeaseStops(t *testing.T) {
	const never = -1

	cases := []struct {
		description string
		interval    time.Duration
		renewDelay  time.Duration // time each renewal takes
		stopAfter   int           // renewals before the stop signal, or never
		closeStop   bool          // close the channel instead of sending on it
		expected    bool          // whether renewLease returns
		renews      int64         // renewals seen: exact if it returns, minimum if not
	}{
		// Positive: the stop signal ends the loop after renewals happened.
		{
			description: "positive: stop after several renewals returns",
			interval:    time.Millisecond,
			stopAfter:   3,
			expected:    true,
			renews:      3,
		},
		{
			description: "positive: closing the channel after several renewals returns",
			interval:    time.Millisecond,
			stopAfter:   2,
			closeStop:   true,
			expected:    true,
			renews:      2,
		},
		// Negative: without a stop signal the loop must keep running.
		{
			description: "negative: no stop signal keeps renewing",
			interval:    time.Millisecond,
			stopAfter:   never,
			expected:    false,
			renews:      3,
		},
		{
			description: "negative: no stop signal and no elapsed interval does nothing",
			interval:    time.Hour,
			stopAfter:   never,
			expected:    false,
			renews:      0,
		},
		// Boundary: stopping at zero and exactly one renewal.
		{
			description: "boundary: stop before the first renewal returns without renewing",
			interval:    time.Hour,
			stopAfter:   0,
			expected:    true,
			renews:      0,
		},
		{
			description: "boundary: stop after exactly one renewal",
			interval:    time.Millisecond,
			stopAfter:   1,
			expected:    true,
			renews:      1,
		},
		// Corner: closed before starting, and renewals slower than the interval.
		{
			description: "corner: channel closed before the first renewal",
			interval:    time.Hour,
			stopAfter:   0,
			closeStop:   true,
			expected:    true,
			renews:      0,
		},
		{
			description: "corner: renewal slower than the interval still stops",
			interval:    time.Millisecond,
			renewDelay:  5 * time.Millisecond,
			stopAfter:   2,
			expected:    true,
			renews:      2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Buffered like ADLv2MultipartBlobCommitInput.RenewLeaseStop, so
			// the stop signal can be sent from inside renew.
			stop := make(chan bool, 1)
			signal := func() {
				if tc.closeStop {
					close(stop)
				} else {
					stop <- true
				}
			}
			var renews atomic.Int64
			renew := func() {
				time.Sleep(tc.renewDelay)
				if renews.Add(1) == int64(tc.stopAfter) {
					signal()
				}
			}
			if tc.stopAfter == 0 {
				signal()
			}

			done := make(chan struct{})
			go func() {
				renewLease(stop, tc.interval, renew)
				close(done)
			}()

			if tc.expected {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("renewLease did not return after the stop signal")
				}
				if got := renews.Load(); got != tc.renews {
					t.Fatalf("renewals = %d, expected %d", got, tc.renews)
				}
				return
			}

			deadline := time.Now().Add(5 * time.Second)
			for renews.Load() < tc.renews && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			select {
			case <-done:
				t.Fatal("renewLease returned without a stop signal")
			case <-time.After(20 * time.Millisecond):
			}
			if got := renews.Load(); got < tc.renews {
				t.Fatalf("renewals = %d, expected at least %d", got, tc.renews)
			}
			// Stop it so the goroutine does not outlive the test.
			signal()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("renewLease did not return after the stop signal")
			}
		})
	}
}

// Use the real multipart methods and an in-memory Azure transport. A virtual
// clock lets each upload reach renewal without sleeping for 30 seconds.
func TestADLv2MultipartStopsRenewal(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		commit, releaseFails bool
	}{
		{"abort", false, false},
		{"abort with failed release", false, true},
		{"commit followed by abort", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &ADLv2{bucket: "test"}
				b.client = adl2PathClient{adl2.NewWithoutDefaults("", "test", "invalid")}
				var renewals, releases atomic.Int32
				b.client.Sender = autorest.SenderFunc(func(req *http.Request) (*http.Response, error) {
					code := http.StatusOK
					switch req.Header.Get("x-ms-lease-action") {
					case "renew":
						renewals.Add(1)
						if !tc.commit {
							// Abort must cancel an in-flight renewal before releasing.
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
					case "release":
						releases.Add(1)
						if tc.releaseFails {
							code = http.StatusForbidden
						}
					}
					return &http.Response{StatusCode: code, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
				})
				upload, err := b.MultipartBlobBegin(&MultipartBlobBeginInput{Key: "object"})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(31 * time.Second)
				synctest.Wait()
				if got := renewals.Load(); got != 1 {
					t.Fatalf("renewals before finish = %d, want 1", got)
				}
				if tc.commit {
					if _, err := b.MultipartBlobCommit(upload); err != nil {
						t.Fatal(err)
					}
				}
				_, err = b.MultipartBlobAbort(upload)
				if (err != nil) != tc.releaseFails {
					t.Fatalf("abort: %v", err)
				}
				time.Sleep(90 * time.Second)
				synctest.Wait()
				if renewals.Load() != 1 || releases.Load() != 1 {
					t.Fatalf("after finish: renewals=%d releases=%d, want 1 each", renewals.Load(), releases.Load())
				}
			})
		})
	}
}
