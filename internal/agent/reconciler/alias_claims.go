package reconciler

import "sync"

var aliasClaims = struct {
	mu       sync.Mutex
	networks map[string]*sync.Mutex
}{networks: map[string]*sync.Mutex{}}

// LockAliasClaims serializes alias claims on one network. Deploys and heals
// of different services run under different service locks, so a claim must
// hold this from its ownership check until the alias is attached: otherwise
// two workloads can both see an alias as free and both attach it. The
// returned function releases the lock.
func LockAliasClaims(network string) (unlock func()) {
	aliasClaims.mu.Lock()
	lock := aliasClaims.networks[network]
	if lock == nil {
		lock = &sync.Mutex{}
		aliasClaims.networks[network] = lock
	}
	aliasClaims.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}
