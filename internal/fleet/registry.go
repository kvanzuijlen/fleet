package fleet

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"time"
)

// Registry maintains the live state of all known devices in the fleet.
type Registry struct {
	mu    sync.RWMutex
	nodes map[string]Node
}

// NewRegistry creates an empty fleet Registry.
func NewRegistry() *Registry {
	return &Registry{
		nodes: make(map[string]Node),
	}
}

// Upsert inserts or updates a node in the registry.
func (r *Registry) Upsert(n Node) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n.Online && n.LastSeen.IsZero() {
		n.LastSeen = time.Now().UTC()
	}
	r.nodes[n.Name] = n
}

// Get retrieves a node by name.
func (r *Registry) Get(name string) (Node, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, ok := r.nodes[name]
	return n, ok
}

// List returns all nodes sorted with local first, then online, then alphabetically.
func (r *Registry) List() []Node {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := slices.Collect(maps.Values(r.nodes))
	slices.SortFunc(out, func(a, b Node) int {
		if a.Local != b.Local {
			if a.Local {
				return -1
			}
			return 1
		}
		if a.Online != b.Online {
			if a.Online {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// OnlineNodes returns all currently reachable nodes.
func (r *Registry) OnlineNodes() []Node {
	all := r.List()
	var online []Node
	for _, n := range all {
		if n.Online {
			online = append(online, n)
		}
	}
	return online
}
