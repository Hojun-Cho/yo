//go:build !darwin

package cpu

import (
	"context"
	"sync/atomic"
)

func wantStageDir(bool, string, string, string) bool { return false }

func (c *cpuClient) newDropHandler(string, *atomic.Bool) func(context.Context, []byte) []byte {
	return nil
}
