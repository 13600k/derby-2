//go:build race

package route

import "github.com/13600k/derby-2/internal/store"

// The race detector makes everything slower, so the servers get more time.
// Otherwise a busy computer makes healthy ones look dead.
func init() { quick = store.Timers{Connect: 5, FirstToken: 0.9, Thinking: 2.4, Gap: 0.9} }
