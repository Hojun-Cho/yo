package fs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func decodeDirPageNames(t *testing.T, pl []byte) ([]string, uint32) {
	t.Helper()
	if len(pl) < 8 {
		t.Fatalf("short readdir page len=%d", len(pl))
	}
	cnt := binary.BigEndian.Uint32(pl[:4])
	b := pl[4:]
	names := make([]string, 0, cnt)
	for range cnt {
		if len(b) < 2 {
			t.Fatal("truncated readdir name len")
		}
		n := int(binary.BigEndian.Uint16(b[:2]))
		b = b[2:]
		if len(b) < n+fsAttrLen {
			t.Fatal("truncated readdir entry")
		}
		names = append(names, string(b[:n]))
		b = b[n+fsAttrLen:]
	}
	if len(b) != 4 {
		t.Fatalf("malformed readdir page rem=%d", len(b))
	}
	return names, binary.BigEndian.Uint32(b)
}

func TestFSDirPagerAndHandleTable(t *testing.T) {
	t.Parallel()

	t.Run("pager_caps_frame_size", func(t *testing.T) {
		t.Parallel()
		pg := newFSDirPager()
		pad := strings.Repeat("x", 240)
		var added int
		for i := range 5000 {
			name := fmt.Sprintf("f%04d_%s", i, pad)
			if !pg.add(name, fsAttr{Type: fsTypeReg, mode: 0o644, nlink: 1}) {
				break
			}
			added++
		}
		if added == 0 || added == 5000 {
			t.Fatalf("pager added = %d, want partial page before maxFSFrameLen", added)
		}
		page := pg.finish(7)
		if len(page) > maxFSFrameLen {
			t.Errorf("page len = %d > maxFSFrameLen (%d)", len(page), maxFSFrameLen)
		}
		names, handle := decodeDirPageNames(t, page)
		if len(names) != added || handle != 7 {
			t.Errorf("decodeDirPageNames = (len=%d handle=%d), want (%d, 7)", len(names), handle, added)
		}
	})

	t.Run("op_readdir_next_isolation_and_close", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		initial := []string{"a.txt", "b.txt", "c.txt", "d.txt"}
		for _, name := range initial {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		tgt := &fsTarget{dirs: &dirHandleTable{}}
		id := tgt.dirs.add(&dirHandle{
			rp:     dir,
			names:  slices.Clone(initial),
			cursor: 2,
		})
		// A file created after the initial snapshot must not leak into subsequent pages.
		if err := os.WriteFile(filepath.Join(dir, "z_late.txt"), []byte("late"), 0o644); err != nil {
			t.Fatal(err)
		}

		msg, err := tgt.opReadDirNext(id)
		if err != nil {
			t.Fatalf("opReadDirNext(%d): %v", id, err)
		}
		got, next := decodeDirPageNames(t, msg)
		if next != 0 || !slices.Equal(got, []string{"c.txt", "d.txt"}) {
			t.Fatalf("opReadDirNext(%d) = (%v, handle=%d), want ([c.txt d.txt], 0)", id, got, next)
		}
		if _, err := tgt.opReadDirNext(id); err == nil {
			t.Error("opReadDirNext after EOF succeeded, want fsErrStale")
		} else if fe, ok := errors.AsType[*fsError](err); !ok || fe.Code != fsErrStale {
			t.Errorf("opReadDirNext after EOF err = %v, want fsErrStale", err)
		}

		earlyID := tgt.dirs.add(&dirHandle{rp: dir, names: slices.Clone(initial), cursor: 1})
		if err := tgt.opCloseHandle(earlyID); err != nil {
			t.Fatalf("opCloseHandle(%d): %v", earlyID, err)
		}
		if _, err := tgt.opReadDirNext(earlyID); err == nil {
			t.Error("opReadDirNext after close succeeded, want fsErrStale")
		} else if fe, ok := errors.AsType[*fsError](err); !ok || fe.Code != fsErrStale {
			t.Errorf("opReadDirNext after close err = %v, want fsErrStale", err)
		}

		if _, err := tgt.opReadDirNext(0); err == nil {
			t.Error("opReadDirNext(0) succeeded, want fsErrInval")
		} else if fe, ok := errors.AsType[*fsError](err); !ok || fe.Code != fsErrInval {
			t.Errorf("opReadDirNext(0) err = %v, want fsErrInval", err)
		}
		if err := tgt.opCloseHandle(0); err == nil {
			t.Error("opCloseHandle(0) succeeded, want fsErrInval")
		} else if fe, ok := errors.AsType[*fsError](err); !ok || fe.Code != fsErrInval {
			t.Errorf("opCloseHandle(0) err = %v, want fsErrInval", err)
		}
	})
}
