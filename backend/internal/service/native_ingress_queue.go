package service

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/semaphore"
)

// Match the first Nginx body threshold. The edge still enforces the
// global limit when two Sub2API workers overlap during a rolling release.
const nativeLargeBodyMin = 1_000_000
const nativeLargeBodyMax = 16 << 20
const nativeLargeWait = 12 * time.Second

// One shared budget per account, including while a group rolls in or out.
// Before an actual message starts only two bodies fit. A third can enter
// while two medium streams drain. Worst-case active wire
// bytes remain bounded by 2 * 16 MiB. This does not bound decoded heap.
const (
	nativeIngressBudget = 4
	nativeFullWeight    = 2
	nativeMediumLimit   = 4_000_000
)

func nativeStreamingWeight(c *gin.Context, account *Account, size int) int64 {
	if c == nil || size < nativeLargeBodyMin || size >= nativeMediumLimit || account.Concurrency < nativeIngressBudget {
		return nativeFullWeight
	}
	// Only the authenticated group may use the lower weight. Never derive
	// this decision from a client-supplied header, session ID or request body.
	configured := account.getExtraString("native_relay_medium_body_group")
	if configured != "" {
		key := getAPIKeyFromContext(c)
		if key != nil && key.GroupID != nil && *key.GroupID > 0 && configured == strconv.FormatInt(*key.GroupID, 10) {
			return 1
		}
	}
	return nativeFullWeight
}

var errNativeIngressBusy = errors.New("native relay large request queue full")

type nativeIngressLane struct {
	streams       sync.Map // nativeRepeatKey -> *nativeStreamOwner; only confirmed live streams
	slots         *semaphore.Weighted
	waiters       chan struct{}
	pressureMu    sync.Mutex
	pressureUntil time.Time
}

func newNativeIngressLane() *nativeIngressLane {
	return &nativeIngressLane{slots: semaphore.NewWeighted(nativeIngressBudget), waiters: make(chan struct{}, 2)}
}

// Each lease has one owner, the synchronous forwarding loop. Never call these
// methods from its network reader goroutine.
type nativeIngressLease struct {
	lane            *nativeIngressLane
	streamingWeight int64
	held            int64
}

func (l *nativeIngressLease) release() {
	if l != nil && l.held > 0 {
		l.lane.slots.Release(l.held)
		l.held = 0
	}
}

func nativeAssistantStart(data string) bool {
	return gjson.Valid(data) && gjson.Get(data, "type").String() == "message_start" &&
		gjson.Get(data, "message.role").String() == "assistant" && gjson.Get(data, "message.id").Type == gjson.String &&
		gjson.Get(data, "message.id").String() != ""
}

func (l *nativeIngressLease) onFirstData(data string) {
	if l == nil || l.held <= l.streamingWeight || l.lane.underPressure() {
		return
	}
	if !nativeAssistantStart(data) {
		return
	}
	l.lane.slots.Release(l.held - l.streamingWeight)
	l.held = l.streamingWeight
	logger.LegacyPrintf("service.gateway", "[NativeIngress] medium stream started, one capacity unit returned")
}

func (lane *nativeIngressLane) acquire(ctx context.Context, timeout time.Duration) (*nativeIngressLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lease := &nativeIngressLease{lane: lane, held: nativeFullWeight, streamingWeight: nativeFullWeight}
	if lane.slots.TryAcquire(nativeFullWeight) {
		return lease, nil
	}
	select {
	case lane.waiters <- struct{}{}:
		defer func() { <-lane.waiters }()
	default:
		return nil, errNativeIngressBusy
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := lane.slots.Acquire(wait, nativeFullWeight); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errNativeIngressBusy
	}
	return lease, nil
}

func (s *GatewayService) nativeIngressLaneFor(id int64) *nativeIngressLane {
	lane, ok := s.nativeIngressLanes.Load(id)
	if !ok {
		lane, _ = s.nativeIngressLanes.LoadOrStore(id, newNativeIngressLane())
	}
	return lane.(*nativeIngressLane)
}

// Only a validated native capacity or memory response reaches this method.
// Even a small request can indicate that the shared account has no free CLI.
// Keep the existing weights of holders and FIFO waiters. New arrivals use the
// old budget for one minute after the last signal. Never retry a tool call.
func (s *GatewayService) noteNativePressure(account *Account) {
	if !account.getExtraBool("native_relay_large_body_queue") || account.getExtraString("native_relay_medium_body_group") == "" {
		return
	}
	lane := s.nativeIngressLaneFor(account.ID)
	lane.pressureMu.Lock()
	lane.pressureUntil = time.Now().Add(time.Minute)
	lane.pressureMu.Unlock()
}

func (lane *nativeIngressLane) underPressure() bool {
	lane.pressureMu.Lock()
	defer lane.pressureMu.Unlock()
	return time.Now().Before(lane.pressureUntil)
}

// Only explicitly configured accounts enter the queue. Lanes retain no
// requests, credentials or session histories.
func (s *GatewayService) acquireNativeIngress(c *gin.Context, account *Account, size int) (*nativeIngressLease, error) {
	if size < nativeLargeBodyMin || size > nativeLargeBodyMax || !account.getExtraBool("native_relay_large_body_queue") {
		return nil, nil
	}
	lane := s.nativeIngressLaneFor(account.ID)
	ctx := c.Request.Context()
	lease, err := lane.acquire(ctx, nativeLargeWait)
	if err == nil {
		if ctx.Err() != nil {
			lease.release()
			return nil, ctx.Err()
		}
		if !lane.underPressure() {
			lease.streamingWeight = nativeStreamingWeight(c, account, size)
		}
	}
	if errors.Is(err, errNativeIngressBusy) {
		if !c.Writer.Written() {
			c.Header("Retry-After", "1")
		}
		MarkResponseCommitted(c)
		WriteAnthropicErrorResponse(c, 429, gin.H{"type": "error", "error": gin.H{
			"type": "overloaded_error", "code": "native_ingress_busy", "message": "Relay capacity is busy; retry later.",
		}})
	}
	return lease, err
}
