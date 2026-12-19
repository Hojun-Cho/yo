//go:build windows

package fs

import "github.com/Hojun-Cho/yo/internal/peer"

func StartMount(*Tree, string, peer.Logf) func() { return func() {} }
