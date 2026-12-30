package apresolve

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	librespot "github.com/devgianlu/go-librespot"
)

// The endpoint directory is the first thing a start asks for, and on slow
// hardware (the SoundTouch speakers STR runs this on) that one request takes
// two to three seconds, with the login waiting behind it. A resolver with a
// Store remembers the last answer: the next start logs in to the remembered
// accesspoint at once, while the directory is asked in the background.
//
// The directory stays in charge. A remembered accesspoint is dialled once;
// after that, and for the dealer and the spclient, which are dialled a single
// time each, the directory's answer is waited for. Only when the directory
// cannot be reached at all are the remembered ones used instead.

// failedLookupHold is how long after a failed background lookup the remembered
// endpoints are used without asking the directory again: asking a directory
// that hangs costs half a minute each time.
const failedLookupHold = time.Minute

// Store keeps the directory's last answer between runs.
type Store interface {
	// LoadEndpoints returns nil without an error when nothing is stored.
	LoadEndpoints() ([]byte, error)
	SaveEndpoints(data []byte) error
}

// UseStore remembers the directory's answers in store. Call it before the
// resolver is used.
func (r *ApResolver) UseStore(store Store) {
	r.store = store

	data, err := store.LoadEndpoints()
	if err != nil {
		r.log.WithError(err).Warn("failed loading the remembered endpoints")
		return
	}
	if len(data) == 0 {
		return
	}

	var known apResolveResponse
	if err := json.Unmarshal(data, &known); err != nil {
		r.log.WithError(err).Warn("the remembered endpoints are unreadable, ignoring them")
		return
	}
	if len(known.Accesspoint) == 0 || len(known.Dealer) == 0 || len(known.Spclient) == 0 {
		return
	}
	// The port order may have been configured since they were stored.
	if len(r.accesspointPorts) > 0 {
		sortByPort(known.Accesspoint, r.accesspointPorts)
	}
	r.remembered = &known
}

// FetchAhead is FetchAll that does not wait when there are remembered
// endpoints to log in with meanwhile.
func (r *ApResolver) FetchAhead(ctx context.Context) error {
	if r.remembered == nil {
		return r.fetchAll(ctx)
	}
	r.fetchInBackground(ctx)
	return nil
}

func (r *ApResolver) fetchAll(ctx context.Context) error {
	start := time.Now()
	if err := r.fetchUrls(ctx, endpointTypeAccesspoint, endpointTypeDealer, endpointTypeSpclient); err != nil {
		return err
	}
	r.log.Infof("endpoint directory answered after %dms", time.Since(start).Milliseconds())
	r.remember()
	return nil
}

// fetchInBackground starts a lookup unless one is running.
func (r *ApResolver) fetchInBackground(ctx context.Context) {
	done := make(chan struct{})

	r.endpointsLock.Lock()
	if r.pending != nil {
		select {
		case <-r.pending:
		default:
			r.endpointsLock.Unlock()
			return
		}
	}
	r.pending = done
	r.endpointsLock.Unlock()

	go func() {
		defer close(done)
		// The caller's context may be that of a single dial. The HTTP client
		// has a timeout of its own.
		err := r.fetchAll(context.WithoutCancel(ctx))

		r.endpointsLock.Lock()
		r.failedAt = time.Time{}
		if err != nil {
			r.failedAt = time.Now()
		}
		r.endpointsLock.Unlock()
		if err != nil {
			r.log.WithError(err).Warn("failed asking the endpoint directory in the background")
		}
	}()
}

func (r *ApResolver) failedJustNow() bool {
	r.endpointsLock.RLock()
	defer r.endpointsLock.RUnlock()
	return !r.failedAt.IsZero() && time.Since(r.failedAt) < failedLookupHold
}

// waitPending waits for the background lookup, if there is one.
func (r *ApResolver) waitPending(ctx context.Context) {
	r.endpointsLock.RLock()
	pending := r.pending
	r.endpointsLock.RUnlock()

	if pending == nil {
		return
	}
	select {
	case <-pending:
	case <-ctx.Done():
	}
}

// earlyAccesspoint is the remembered accesspoint to dial while the directory
// has not answered yet.
func (r *ApResolver) earlyAccesspoint() (string, bool) {
	r.endpointsLock.RLock()
	defer r.endpointsLock.RUnlock()

	if r.pending == nil || r.remembered == nil || len(r.endpoints[endpointTypeAccesspoint]) > 0 {
		return "", false
	}
	select {
	case <-r.pending:
		return "", false
	default:
		return r.remembered.Accesspoint[0], true
	}
}

// firstThenDirectory hands out addr once and the directory's accesspoints from
// then on.
func (r *ApResolver) firstThenDirectory(addr string) librespot.GetAddressFunc {
	r.log.Info("logging in to the remembered accesspoint, the endpoint directory is asked meanwhile")

	used := false
	var directory librespot.GetAddressFunc
	return func(ctx context.Context) string {
		if !used {
			used = true
			return addr
		}
		if directory == nil {
			next, err := r.getFunc(ctx, endpointTypeAccesspoint)
			if err != nil {
				r.log.WithError(err).Warn("failed getting another accesspoint")
				return addr
			}
			directory = next
		}
		return directory(ctx)
	}
}

func (r *ApResolver) rememberedAddrs(type_ endpointType) []string {
	if r.remembered == nil {
		return nil
	}
	switch type_ {
	case endpointTypeAccesspoint:
		return r.remembered.Accesspoint
	case endpointTypeDealer:
		return r.remembered.Dealer
	case endpointTypeSpclient:
		return r.remembered.Spclient
	default:
		return nil
	}
}

// remember stores the directory's answer when it names other endpoints than
// the stored one. The directory shuffles its lists, so the order alone is no
// reason to write to flash.
func (r *ApResolver) remember() {
	if r.store == nil {
		return
	}

	r.endpointsLock.RLock()
	fresh := apResolveResponse{
		Accesspoint: r.endpoints[endpointTypeAccesspoint],
		Dealer:      r.endpoints[endpointTypeDealer],
		Spclient:    r.endpoints[endpointTypeSpclient],
	}
	r.endpointsLock.RUnlock()

	if len(fresh.Accesspoint) == 0 || len(fresh.Dealer) == 0 || len(fresh.Spclient) == 0 {
		return
	}
	if known := r.remembered; known != nil && sameSet(known.Accesspoint, fresh.Accesspoint) &&
		sameSet(known.Dealer, fresh.Dealer) && sameSet(known.Spclient, fresh.Spclient) {
		return
	}

	data, err := json.Marshal(fresh)
	if err == nil {
		err = r.store.SaveEndpoints(data)
	}
	if err != nil {
		r.log.WithError(err).Warn("failed remembering the endpoints")
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
