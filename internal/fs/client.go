package fs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
)

// PeerHome queries the local daemon for peerName's wire home directory (e.g. "/home/u" or "/c/Users/u").
func PeerHome(ctx context.Context, lc *peer.LocalClient, peerName string) (string, error) {
	meta, err := appendCPMeta(localCPHome, 0, peerName)
	if err != nil {
		return "", err
	}
	rep, err := lc.Call(ctx, peer.OpCP, 0, meta, nil)
	if err != nil {
		return "", err
	}
	if len(rep.Body) == 0 {
		return "", errors.New("malformed local home reply")
	}
	return string(rep.Body), nil
}

type errStreamWriter struct {
	sw  *localStreamWriter
	err error
}

func (w *errStreamWriter) Write(p []byte) (int, error) {
	n, err := w.sw.Write(p)
	if err != nil && w.err == nil {
		w.err = err
	}
	return n, err
}

func pushRawStream(ctx context.Context, lc *peer.LocalClient, cpFlags uint8, dstPeer, dstPath, srcBase string, mode uint32, r io.Reader) error {
	meta, err := appendCPMeta(localCPPut, cpFlags, dstPeer, dstPath, srcBase)
	if err != nil {
		return err
	}
	var modeBuf [4]byte
	binary.BigEndian.PutUint32(modeBuf[:], mode&0o777)
	hc, _, err := lc.OpenStream(ctx, peer.OpCP, 0, meta, modeBuf[:])
	if err != nil {
		return err
	}
	defer hc.Close()
	stopCtx := context.AfterFunc(ctx, func() { _ = hc.Close() })
	defer stopCtx()

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()

	type statusResult struct {
		st  peer.Status
		msg string
		err error
	}
	stCh := make(chan statusResult, 1)
	go func() {
		st, msg, serr := readLocalCPStatus(hc)
		stCh <- statusResult{st: st, msg: msg, err: serr}
		wcancel()
	}()

	tw := &errStreamWriter{sw: newLocalStreamWriter(hc)}
	werr := copyReaderCtx(wctx, tw, r)
	if werr != nil && tw.err == nil {
		var res statusResult
		select {
		case res = <-stCh:
		default:
			_ = hc.Close()
			res = <-stCh
		}
		if res.err == nil && res.st != peer.StatusOK {
			return &peer.RPCError{Status: res.st, Msg: res.msg}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(werr, context.Canceled) && res.err != nil {
			return fmt.Errorf("daemon closed cp stream without status: %w", res.err)
		}
		return werr
	}
	if werr == nil {
		werr = tw.sw.Close()
	}
	if !sys.CloseWrite(hc) && werr != nil {
		_ = hc.Close()
	}
	res := <-stCh
	if res.err == nil && res.st != peer.StatusOK {
		return &peer.RPCError{Status: res.st, Msg: res.msg}
	}
	if werr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return werr
	}
	if res.err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("daemon closed cp stream without status: %w", res.err)
	}
	return nil
}

func copyReaderCtx(ctx context.Context, w io.Writer, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f, ok := r.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
			buf := make([]byte, localCPChunkSize)
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				n, rerr := f.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return werr
					}
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						return nil
					}
					return rerr
				}
			}
		}
	}

	type chunk struct {
		buf []byte
		n   int
		err error
	}
	free := make(chan []byte, 2)
	free <- make([]byte, localCPChunkSize)
	free <- make([]byte, localCPChunkSize)
	ch := make(chan chunk)
	go func() {
		for {
			var buf []byte
			select {
			case buf = <-free:
			case <-ctx.Done():
				return
			}
			n, rerr := r.Read(buf)
			select {
			case ch <- chunk{buf: buf, n: n, err: rerr}:
			case <-ctx.Done():
				return
			}
			if rerr != nil {
				return
			}
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case c := <-ch:
			if c.n > 0 {
				if _, werr := w.Write(c.buf[:c.n]); werr != nil {
					return werr
				}
			}
			if c.err != nil {
				if errors.Is(c.err, io.EOF) {
					return nil
				}
				return c.err
			}
			free <- c.buf
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// PushReader streams raw bytes from r to dstPeer:dstPath through lc.
func PushReader(ctx context.Context, lc *peer.LocalClient, r io.Reader, dstPeer, dstPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entryName := path.Base(dstPath)
	if entryName == "" || entryName == "." || entryName == "/" {
		return fmt.Errorf("invalid destination path %q", dstPath)
	}
	return pushRawStream(ctx, lc, 0, dstPeer, dstPath, "", 0o644, r)
}

// Push copies a single regular local file src to dstPeer:dstPath through lc.
func Push(ctx context.Context, lc *peer.LocalClient, src, dstPeer, dstPath string, intoDir bool) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("cannot copy directory %q", src)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", src)
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	var cpFlags uint8
	if intoDir {
		cpFlags |= localCPFlagInto
	}
	return pushRawStream(ctx, lc, cpFlags, dstPeer, dstPath, filepath.Base(src), uint32(fi.Mode().Perm()), f)
}

func pullRawStream(ctx context.Context, lc *peer.LocalClient, srcPeer, srcPath string, consume func(io.Reader, os.FileMode) error) error {
	meta, err := appendCPMeta(localCPGet, 0, srcPeer, srcPath)
	if err != nil {
		return err
	}
	hc, head, err := lc.OpenStream(ctx, peer.OpCP, 0, meta, nil)
	if err != nil {
		return err
	}
	defer hc.Close()
	stopCtx := context.AfterFunc(ctx, func() { _ = hc.Close() })
	defer stopCtx()

	mode := os.FileMode(0o644)
	if len(head.Extra) == 4 {
		if m := os.FileMode(binary.BigEndian.Uint32(head.Extra)) & 0o777; m != 0 {
			mode = m
		}
	}
	sr := newLocalStreamReader(hc)
	cerr := consume(sr, mode)
	if cerr == nil {
		if _, derr := io.Copy(io.Discard, sr); derr != nil {
			cerr = derr
		}
	} else if sr.err == nil {
		_, _ = io.CopyN(io.Discard, sr, 64<<10)
	}
	if re, ok := errors.AsType[*peer.RPCError](sr.err); ok {
		return re
	}
	if cerr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return cerr
}

// PullWriter streams the contents of srcPeer:srcPath to w through lc.
func PullWriter(ctx context.Context, lc *peer.LocalClient, srcPeer, srcPath string, w io.Writer) error {
	return pullRawStream(ctx, lc, srcPeer, srcPath, func(r io.Reader, _ os.FileMode) error {
		_, err := io.Copy(w, r)
		return err
	})
}

func removeRootTemp(root *os.Root, name string) {
	if runtime.GOOS == "windows" {
		_ = root.Chmod(name, 0o600)
	}
	_ = root.Remove(name)
}

// Pull copies a single regular file from srcPeer:srcPath to local path dstLocal through lc.
func Pull(ctx context.Context, lc *peer.LocalClient, srcPeer, srcPath, dstLocal string) error {
	intoDir := strings.HasSuffix(dstLocal, "/") || strings.HasSuffix(dstLocal, string(filepath.Separator))
	var existingFI os.FileInfo
	if fi, err := os.Stat(dstLocal); err == nil {
		existingFI = fi
		if fi.IsDir() {
			intoDir = true
		}
	}
	if intoDir {
		base := path.Base(srcPath)
		if !validBaseName(base) {
			return fmt.Errorf("invalid source filename %q", srcPath)
		}
		dstLocal = filepath.Join(dstLocal, base)
		existingFI = nil
		if fi, err := os.Stat(dstLocal); err == nil {
			existingFI = fi
		}
	}
	if existingFI != nil && existingFI.IsDir() {
		return fmt.Errorf("%s: is a directory", dstLocal)
	}
	if existingFI != nil && !existingFI.Mode().IsRegular() {
		return pullRawStream(ctx, lc, srcPeer, srcPath, func(r io.Reader, _ os.FileMode) error {
			f, err := os.OpenFile(dstLocal, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, r)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			return err
		})
	}
	if resolved, err := filepath.EvalSymlinks(dstLocal); err == nil {
		dstLocal = resolved
	}

	return pullRawStream(ctx, lc, srcPeer, srcPath, func(r io.Reader, remoteMode os.FileMode) error {
		root, err := os.OpenRoot(filepath.Dir(dstLocal))
		if err != nil {
			return err
		}
		defer root.Close()
		name := filepath.Base(dstLocal)
		existingReg := false
		perm := remoteMode
		if fi, lerr := root.Lstat(name); lerr == nil {
			if fi.IsDir() {
				return fmt.Errorf("%s: is a directory", dstLocal)
			}
			if fi.Mode().IsRegular() {
				existingReg = true
				perm = fi.Mode().Perm()
			}
		}
		createMode := perm
		if existingReg {
			createMode = 0o600
		}
		tmp := ".yo-cp-" + sys.RandHex()[:16]
		f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, createMode)
		if err != nil {
			return err
		}
		_, cerr := io.Copy(f, r)
		if err := f.Close(); cerr == nil {
			cerr = err
		}
		if cerr != nil {
			removeRootTemp(root, tmp)
			return cerr
		}
		if existingReg && perm != 0o600 {
			if err := root.Chmod(tmp, perm); err != nil {
				removeRootTemp(root, tmp)
				return err
			}
		}
		if runtime.GOOS == "windows" {
			if fi, err := root.Lstat(name); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				_ = root.Remove(name)
			}
		}
		if err := renameReplaceRoot(root, tmp, name); err != nil {
			removeRootTemp(root, tmp)
			return err
		}
		return nil
	})
}
