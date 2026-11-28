//go:build !unix

package submit

import (
	"context"
	"fmt"
)

// The contest agent is a Unix program. Rather than using a stale-prone lock
// file on other systems, fail clearly instead of risking duplicate submissions.
func lockState(ctx context.Context, path string) (func() error, error) {
	return nil, fmt.Errorf("exclusive submission state locking requires a Unix flock implementation")
}
