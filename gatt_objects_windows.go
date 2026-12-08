package bluetooth

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	// gattReleaseWait is how long a release waits for running GATT calls: a
	// little longer than the longest one, asyncOperationTimeout.
	gattReleaseWait = 12 * time.Second

	// gattDisconnectWait is that wait inside Disconnect, which has
	// disconnectTimeout for all of its steps.
	gattDisconnectWait = 500 * time.Millisecond

	// gattSettleDelay is Bleak's workaround: closing a service right after its
	// notification handlers are removed can hang on Windows 11.
	gattSettleDelay = 100 * time.Millisecond
)

// gattObjects owns what the discoveries of one link hand out: services,
// characteristics and notification handlers. They are dead once the link
// drops. Unreleased they stay in Windows for the life of the process, a few
// dozen more for every reconnect.
type gattObjects struct {
	// inUse is read-held by every call into one of the objects and write-held
	// while they are released: no call ever runs on a released object.
	inUse      sync.RWMutex
	generation atomic.Uint64 // counts releases; objects of an earlier one are gone

	mu            sync.Mutex
	subscriptions map[any]func() // per characteristic: removes its notification handler
	closes        []func()       // each closes one service
	releases      []func()       // each drops the reference to one service or characteristic
}

// use runs a call into an object of the given generation, or refuses when
// that generation has been released.
func (g *gattObjects) use(generation uint64, call func() error) error {
	g.inUse.RLock()
	defer g.inUse.RUnlock()
	if g.generation.Load() != generation {
		return errDeviceClosed
	}
	return call()
}

func (g *gattObjects) addService(closeService, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closes = append(g.closes, closeService)
	g.releases = append(g.releases, release)
}

func (g *gattObjects) addCharacteristic(release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releases = append(g.releases, release)
}

func (g *gattObjects) subscribe(characteristic any, cancel func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.subscriptions == nil {
		g.subscriptions = make(map[any]func())
	}
	g.subscriptions[characteristic] = cancel
}

// unsubscribe removes one characteristic's notification handler, if it has one.
func (g *gattObjects) unsubscribe(characteristic any) {
	g.mu.Lock()
	cancel := g.subscriptions[characteristic]
	delete(g.subscriptions, characteristic)
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// release retires every object handed out so far, in Bleak's order: handlers,
// services, then the references. The references are dropped only when no call
// into the objects is running; when one still is after wait, Windows is stuck
// in it and that generation is leaked. step names what the release is doing,
// for tracing.
func (g *gattObjects) release(wait time.Duration, step func(name string) (done func())) (freed bool) {
	done := step("waiting for running GATT calls")
	idle := tryLockWithin(&g.inUse, wait)
	done()
	if idle {
		defer g.inUse.Unlock()
	}
	generation := g.generation.Add(1) - 1

	g.mu.Lock()
	subscriptions, closes, releases := g.subscriptions, g.closes, g.releases
	g.subscriptions, g.closes, g.releases = nil, nil, nil
	g.mu.Unlock()
	debugf("retiring GATT generation %d: %d notification handlers, %d services, %d references",
		generation, len(subscriptions), len(closes), len(releases))

	done = step("removing the notification handlers")
	for _, cancel := range subscriptions {
		cancel()
	}
	done()

	time.Sleep(gattSettleDelay)

	// Windows keeps open services for seconds and answers AccessDenied to
	// the next discovery of their characteristics.
	done = step("closing the services")
	for _, closeService := range closes {
		closeService()
	}
	done()

	if !idle {
		debugf("GATT generation %d leaked: a call into it is still running after %s", generation, wait)
		return false
	}
	done = step("releasing the GATT references")
	for _, release := range releases {
		release()
	}
	done()
	return true
}

// tryLockWithin write-locks without queueing: a queued writer would block
// every new reader behind a call that may never return.
func tryLockWithin(lock *sync.RWMutex, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if lock.TryLock() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
