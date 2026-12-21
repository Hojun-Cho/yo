//go:build windows

package host

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

var (
	procOpenClipboard          = sys.ModUser32.NewProc("OpenClipboard")
	procCloseClipboard         = sys.ModUser32.NewProc("CloseClipboard")
	procEmptyClipboard         = sys.ModUser32.NewProc("EmptyClipboard")
	procIsClipboardFormatAvail = sys.ModUser32.NewProc("IsClipboardFormatAvailable")
	procGetClipboardData       = sys.ModUser32.NewProc("GetClipboardData")
	procSetClipboardData       = sys.ModUser32.NewProc("SetClipboardData")
	procGlobalAlloc            = sys.ModKernel32.NewProc("GlobalAlloc")
	procGlobalLock             = sys.ModKernel32.NewProc("GlobalLock")
	procGlobalUnlock           = sys.ModKernel32.NewProc("GlobalUnlock")
	procGlobalFree             = sys.ModKernel32.NewProc("GlobalFree")
	procGlobalSize             = sys.ModKernel32.NewProc("GlobalSize")
)

func winPtr[T any](addr uintptr) *T {
	return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&addr)))
}

func openWinClipboard(ctx context.Context) error {
	var lastErr error
	for attempt := range 5 {
		if err := ctx.Err(); err != nil {
			return err
		}
		r1, _, err := procOpenClipboard.Call(0)
		if r1 != 0 {
			return nil
		}
		lastErr = err
		if attempt == 4 {
			break
		}
		t := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	return fmt.Errorf("OpenClipboard: %w", lastErr)
}

func platformSnarfRead(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openWinClipboard(ctx); err != nil {
		return nil, err
	}
	defer procCloseClipboard.Call()

	if avail, _, _ := procIsClipboardFormatAvail.Call(cfUnicodeText); avail == 0 {
		return nil, nil
	}
	hMem, _, err := procGetClipboardData.Call(cfUnicodeText)
	if hMem == 0 {
		return nil, fmt.Errorf("GetClipboardData: %w", err)
	}
	sizeBytes, _, _ := procGlobalSize.Call(hMem)
	totalUnits := int(sizeBytes / 2)
	if totalUnits == 0 {
		return nil, nil
	}
	maxUnits := 2*proto.MaxSnarfBytes + 2
	nUnits := min(totalUnits, maxUnits)
	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return nil, fmt.Errorf("GlobalLock: %w", err)
	}
	defer procGlobalUnlock.Call(hMem)

	raw := unsafe.Slice(winPtr[uint16](ptr), nUnits)
	end := slices.Index(raw, 0)
	if end < 0 {
		if totalUnits > maxUnits {
			return nil, snarfTooLargeErr(proto.MaxSnarfBytes)
		}
		end = len(raw)
	}
	return []byte(strings.ReplaceAll(string(utf16.Decode(raw[:end])), "\r\n", "\n")), nil
}

func platformSnarfWrite(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openWinClipboard(ctx); err != nil {
		return err
	}
	defer procCloseClipboard.Call()

	if r1, _, err := procEmptyClipboard.Call(); r1 == 0 {
		return fmt.Errorf("EmptyClipboard: %w", err)
	}
	norm := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n", "\r\n")
	u16 := append(utf16.Encode([]rune(norm)), 0)
	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, uintptr(len(u16)*2))
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock: %w", err)
	}
	copy(unsafe.Slice(winPtr[uint16](ptr), len(u16)), u16)
	procGlobalUnlock.Call(hMem)

	if r1, _, err := procSetClipboardData.Call(cfUnicodeText, hMem); r1 == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData: %w", err)
	}
	return nil
}
