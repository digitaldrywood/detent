package platformstore

import (
	"sync"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type keyStreamScope struct {
	key          string
	organization tracker.OrganizationID
	project      tracker.ProjectID
}

type keyStreamSignal struct {
	changed   chan struct{}
	watchers  int
	mutations int
}

type keyStreams struct {
	mu      sync.Mutex
	signals map[keyStreamScope]*keyStreamSignal
}

func (s *keyStreams) signal(scope keyStreamScope) *keyStreamSignal {
	signal := s.signals[scope]
	if signal == nil {
		signal = &keyStreamSignal{changed: make(chan struct{})}
		if s.signals == nil {
			s.signals = make(map[keyStreamScope]*keyStreamSignal)
		}
		s.signals[scope] = signal
	}
	return signal
}

func (r *Repository) WatchKeyStream(key string, organization tracker.OrganizationID, project tracker.ProjectID) (changed func() bool, release func()) {
	scopes := [...]keyStreamScope{
		{key: key},
		{key: key, organization: organization},
		{key: key, organization: organization, project: project},
	}
	var signals [len(scopes)]*keyStreamSignal
	s := &r.keyStreams
	s.mu.Lock()
	for i, scope := range scopes {
		signals[i] = s.signal(scope)
		signals[i].watchers++
	}
	s.mu.Unlock()
	return func() bool {
			select {
			case <-signals[0].changed:
			case <-signals[1].changed:
			case <-signals[2].changed:
			default:
				return false
			}
			return true
		}, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for i, scope := range scopes {
				signal := signals[i]
				signal.watchers--
				if signal.watchers == 0 && signal.mutations == 0 && s.signals[scope] == signal {
					delete(s.signals, scope)
				}
			}
		}
}

func (s *keyStreams) beginChange(scope keyStreamScope) func() {
	s.mu.Lock()
	signal := s.signal(scope)
	if signal.mutations == 0 {
		close(signal.changed)
	}
	signal.mutations++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		signal.mutations--
		if signal.mutations == 0 {
			delete(s.signals, scope)
		}
	}
}
