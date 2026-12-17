//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type stickyWritebackContextKey struct{}

type stickyWritebackCall struct {
	err         error
	groupID     int64
	account     int64
	session     string
	ttl         time.Duration
	value       any
	deadline    time.Time
	replaceable []int64
}

type stickyWritebackCache struct {
	service.GatewayCache
	accountID int64
	// readErr is returned by the first lookup only, then cleared: the binding
	// lookup at request start fails while later reads see the key again.
	readErr  error
	finished bool
	calls    []stickyWritebackCall
	lookups  []int64
}

func (s *stickyWritebackCache) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	s.lookups = append(s.lookups, s.accountID)
	if s.readErr != nil {
		err := s.readErr
		s.readErr = nil
		return 0, err
	}
	return s.accountID, nil
}

func (s *stickyWritebackCache) record(ctx context.Context, groupID int64, session string, account int64, ttl time.Duration, replaceable []int64) {
	deadline, _ := ctx.Deadline()
	s.calls = append(s.calls, stickyWritebackCall{
		err: ctx.Err(), groupID: groupID, account: account, session: session, ttl: ttl,
		value: ctx.Value(stickyWritebackContextKey{}), deadline: deadline,
		replaceable: append([]int64(nil), replaceable...),
	})
}

func (s *stickyWritebackCache) SetSessionAccountID(ctx context.Context, groupID int64, session string, account int64, ttl time.Duration) error {
	if s.finished {
		s.record(ctx, groupID, session, account, ttl, nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.accountID = account
	return nil
}

// CompareAndBindSessionAccountID mirrors the Redis compare-and-bind script: a
// key already holding the account only gets its TTL refreshed, a missing key or
// one holding an account this request failed over from is overwritten, anything
// else was rebound by another request and is left alone.
func (s *stickyWritebackCache) CompareAndBindSessionAccountID(ctx context.Context, groupID int64, session string, account int64, replaceable []int64, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.accountID == account {
		if s.finished {
			s.record(ctx, groupID, session, account, ttl, replaceable)
		}
		return true, nil
	}
	if s.accountID == 0 || slices.Contains(replaceable, s.accountID) {
		if s.finished {
			s.record(ctx, groupID, session, account, ttl, replaceable)
		}
		s.accountID = account
		return true, nil
	}
	return false, nil
}

func (s *stickyWritebackCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (s *stickyWritebackCache) DeleteSessionAccountID(context.Context, int64, string) error {
	s.accountID = 0
	return nil
}

// stickyWritebackUpstream answers per account with a freshly built response, so
// a failover row can fail on the first account and serve on the second.
type stickyWritebackUpstream struct {
	service.HTTPUpstream
	responses map[int64]func() *http.Response
	seen      []int64
}

func (u *stickyWritebackUpstream) DoWithTLS(_ *http.Request, _ string, accountID int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.seen = append(u.seen, accountID)
	build, ok := u.responses[accountID]
	if !ok {
		return nil, fmt.Errorf("no upstream response for account %d", accountID)
	}
	return build(), nil
}

const preContentHandlerCreated = `data: {"type":"response.created","response":{"id":"resp_pc","object":"response","model":"gpt-5.4","status":"in_progress","output":[]}}` + "\n\n"

func preContentSSEResponse(body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}
}

type unexpectedEOFReader struct{}

func (unexpectedEOFReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
