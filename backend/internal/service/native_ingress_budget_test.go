package service

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const budgetMessageStart = `{"type":"message_start","message":{"role":"assistant","id":"msg_fixture"}}`

func budgetFixture(group int64) (*gin.Context, *Account) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	c.Set("api_key", &APIKey{GroupID: &group})
	return c, &Account{ID: 31, Concurrency: 20, Extra: map[string]any{
		"native_relay_large_body_queue":  true,
		"native_relay_medium_body_group": "17",
	}}
}

func TestNativeIngressBudgetOptIn(t *testing.T) {
	c, a := budgetFixture(17)
	for _, tt := range []struct {
		size int
		want int64
	}{
		{1000000, 1}, {3999999, 1}, {4000000, 2}, {8000000, 2}, {16 << 20, 2},
	} {
		require.Equal(t, tt.want, nativeStreamingWeight(c, a, tt.size))
	}
	other, _ := budgetFixture(18)
	require.EqualValues(t, 2, nativeStreamingWeight(other, a, 1000000))
	c.Set("api_key", &APIKey{})
	require.EqualValues(t, 2, nativeStreamingWeight(c, a, 1000000))
	c, a = budgetFixture(17)
	a.Concurrency = 3
	require.EqualValues(t, 2, nativeStreamingWeight(c, a, 1000000))
	a.Concurrency = 20
	for _, bad := range []any{nil, 17, 17.5, "017", "+17", "-17", " 17", "17abc", false, "0"} {
		a.Extra["native_relay_medium_body_group"] = bad
		require.EqualValues(t, 2, nativeStreamingWeight(c, a, 1000000))
	}
}
func TestNativeIngressBudgetSharedAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a := budgetFixture(17)
		other, _ := budgetFixture(18)
		s := &GatewayService{}
		releases := []func(){}
		for _, v := range []struct {
			c    *gin.Context
			size int
		}{{c, 1300000}, {c, 2800000}, {other, 16500000}} {
			f, err := s.acquireNativeIngress(v.c, a, v.size)
			require.NoError(t, err)
			require.NotNil(t, f)
			f.onFirstData(budgetMessageStart)
			releases = append(releases, f.release)
		}
		x, _ := s.nativeIngressLanes.Load(a.ID)
		l := x.(*nativeIngressLane)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, e := l.acquire(ctx, time.Second); done <- e }()
		synctest.Wait()
		require.Len(t, l.waiters, 1)
		releases[0]()
		// A free half-slot cannot start an additional request.
		f, e := l.acquire(context.Background(), time.Millisecond*5)
		require.ErrorIs(t, e, errNativeIngressBusy)
		require.Nil(t, f)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		for _, release := range releases[1:] {
			release()
		}
		require.Empty(t, l.waiters)
		for i := 0; i < 2; i++ {
			release, e := l.acquire(context.Background(), time.Second)
			require.NoError(t, e)
			defer release.release()
		}
	})
}

func TestNativeIngressPressureBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a := budgetFixture(17)
		s := &GatewayService{}
		s.noteNativePressure(a)
		l := s.nativeIngressLaneFor(a.ID)
		require.True(t, l.underPressure())
		require.False(t, s.nativeIngressLaneFor(a.ID+1).underPressure())
		probe := func(expected int64) {
			release, e := s.acquireNativeIngress(c, a, nativeLargeBodyMin)
			require.NoError(t, e)
			defer release.release()
			release.onFirstData(budgetMessageStart)
			spare := nativeIngressBudget - expected
			require.True(t, l.slots.TryAcquire(spare))
			defer l.slots.Release(spare)
			require.False(t, l.slots.TryAcquire(1))
		}
		probe(2)
		time.Sleep(45 * time.Second)
		s.noteNativePressure(a)
		time.Sleep(30 * time.Second)
		probe(2)
		time.Sleep(30 * time.Second)
		probe(1)
		delete(a.Extra, "native_relay_medium_body_group")
		s.noteNativePressure(a)
		require.False(t, l.underPressure())
		probe(2)
	})
}

func TestNativeIngressDoesNotSpendBeforeMessage(t *testing.T) {
	c, a := budgetFixture(17)
	s := &GatewayService{}
	l, e := s.acquireNativeIngress(c, a, nativeLargeBodyMin)
	require.NoError(t, e)
	defer l.release()
	for _, data := range []string{`{"type":"ping"}`, `{"type":"error"}`, `{"type":"message_start","message":{}}`, `{"type":"message_start","message":{"role":"user","id":"id"}}`, `{"type":"message_start"`} {
		l.onFirstData(data)
		require.EqualValues(t, 2, l.held)
	}
	l.onFirstData(budgetMessageStart)
	l.onFirstData(budgetMessageStart)
	require.EqualValues(t, 1, l.held)
	l.release()
	require.True(t, l.lane.slots.TryAcquire(4))
	l.lane.slots.Release(4)
}

// Both introductory requests must actually start a paid stream before
// a third can enter. A fourth stays blocked until a stream has fully ended.
func TestNativeIngressTwoStartsPermitOneMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &GatewayService{}
		c, a := budgetFixture(17)
		first, e := s.acquireNativeIngress(c, a, nativeLargeBodyMin)
		require.NoError(t, e)
		defer first.release()
		second, e := s.acquireNativeIngress(c, a, nativeLargeBodyMin)
		require.NoError(t, e)
		defer second.release()
		finished := make(chan *nativeIngressLease, 1)
		next := func() {
			ctx, _ := budgetFixture(17)
			l, err := s.acquireNativeIngress(ctx, a, nativeLargeBodyMin)
			if err != nil {
				t.Error(err)
			}
			finished <- l
		}
		go next()
		synctest.Wait()
		first.onFirstData(budgetMessageStart)
		synctest.Wait()
		require.Empty(t, finished)
		second.onFirstData(budgetMessageStart)
		synctest.Wait()
		require.Len(t, finished, 1)
		third := <-finished
		defer third.release()
		third.onFirstData(budgetMessageStart)
		go next()
		synctest.Wait()
		require.Empty(t, finished)
		first.release()
		fourth := <-finished
		require.NotNil(t, fourth)
		fourth.release()
		second.release()
		third.release()
		require.True(t, first.lane.slots.TryAcquire(nativeIngressBudget))
		first.lane.slots.Release(nativeIngressBudget)
	})
}

func TestNativeIngressPressureWhileStarting(t *testing.T) {
	s := &GatewayService{}
	c, a := budgetFixture(17)
	lease, err := s.acquireNativeIngress(c, a, nativeLargeBodyMin)
	require.NoError(t, err)
	defer lease.release()
	s.noteNativePressure(a)
	lease.onFirstData(budgetMessageStart)
	require.EqualValues(t, nativeFullWeight, lease.held)
}
