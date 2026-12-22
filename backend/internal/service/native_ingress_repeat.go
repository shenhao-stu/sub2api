package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Stay below the relay's response-header deadline. Only one exact repeat
// waits here. Neither the original stream nor its deadline is changed.
const nativeRepeatWait = 240 * time.Second

var errNativeRepeat = errors.New("native_request_in_flight_no_replay")

type nativeRepeatKey struct {
	user, key, group int64
	body             [sha256.Size]byte
}

// One entry per live stream in this worker. No response, credentials or
// conversation data is copied between requests. Closing done publishes ok.
type nativeStreamOwner struct {
	lane       *nativeIngressLane
	key        nativeRepeatKey
	done       chan struct{}
	waiting    atomic.Bool
	registered bool
	ok         bool
}

func (s *GatewayService) nativeStreamCandidate(c *gin.Context, account *Account, wire []byte) *nativeStreamOwner {
	if c == nil || c.Request == nil || account == nil || account.ID <= 0 || !account.getExtraBool("native_relay_large_body_queue") || len(wire) > nativeLargeBodyMax {
		return nil
	}
	group := account.getExtraString("native_relay_repeat_wait_group")
	if group == "" {
		return nil
	}
	k := getAPIKeyFromContext(c)
	if k == nil || k.ID <= 0 || k.UserID <= 0 || k.GroupID == nil || *k.GroupID <= 0 || strconv.FormatInt(*k.GroupID, 10) != group {
		return nil
	}
	// Without caller session identity, identical short prompts can be unrelated.
	id := gjson.GetBytes(wire, "metadata.user_id")
	if id.Type != gjson.String || id.Str == "" {
		return nil
	}
	return &nativeStreamOwner{
		lane: s.nativeIngressLaneFor(account.ID),
		key:  nativeRepeatKey{user: k.UserID, key: k.ID, group: *k.GroupID, body: sha256.Sum256(wire)},
		done: make(chan struct{}),
	}
}

// The first valid upstream start is the only positive ownership signal.
// Concurrent requests before that point still use normal native admission.
func (o *nativeStreamOwner) start(data string) {
	if o == nil || o.registered || !nativeAssistantStart(data) {
		return
	}
	_, loaded := o.lane.streams.LoadOrStore(o.key, o)
	o.registered = !loaded
}

func (o *nativeStreamOwner) finish() {
	if o != nil && o.registered {
		o.lane.streams.CompareAndDelete(o.key, o)
		close(o.done)
	}
}

func (o *nativeStreamOwner) wait(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !o.waiting.CompareAndSwap(false, true) {
		return errNativeRepeat
	}
	defer o.waiting.Store(false)
	timer := time.NewTimer(nativeRepeatWait)
	defer timer.Stop()
	select {
	case <-o.done:
		// On confirmed completion let the native replay cache decide. Never
		// forward a waiting repeat on an incomplete or failed original.
		if o.ok {
			return ctx.Err()
		}
	case <-timer.C:
		logger.LegacyPrintf("service.gateway", "[NativeIngress] exact repeat wait expired")
	case <-ctx.Done():
		return ctx.Err()
	}
	return errNativeRepeat
}

func (o *nativeStreamOwner) join(c *gin.Context) error {
	if o == nil {
		return nil
	}
	entry, exists := o.lane.streams.Load(o.key)
	if !exists {
		return nil
	}
	ctx := c.Request.Context()
	logger.LegacyPrintf("service.gateway", "[NativeIngress] exact repeat observed")
	_, err := awaitAnthropicUpstream(c, func() (struct{}, error) { return struct{}{}, entry.(*nativeStreamOwner).wait(ctx) })
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		MarkResponseCommitted(c)
		if ctx.Err() == nil {
			WriteAnthropicErrorResponse(c, http.StatusBadRequest, gin.H{"type": "error", "error": gin.H{
				"type": "invalid_request_error", "code": errNativeRepeat.Error(),
				"message": "An identical request is still running or ended without a complete answer. Check the original request before continuing.",
			}})
		}
	}
	return err
}
