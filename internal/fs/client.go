package fs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
)

const skipManifestTruncatedWarn = "yo cp: warning: skip manifest limit reached; transferring remaining files"

type CopyOptions struct {
	Recursive bool
	Update    bool
	IntoDir   bool
	OnWarn    func(msg string)
}

func (o CopyOptions) warn(msg string) {
	if o.OnWarn != nil {
		o.OnWarn(msg)
	}
}

func fetchManifest(ctx context.Context, lc *peer.LocalClient, peerName, dstPath, rootName string, recursive, intoDir bool) ([]byte, bool, error) {
	var cpFlags uint8
	if recursive {
		cpFlags |= localCPFlagRecursive
	}
	if intoDir {
		cpFlags |= localCPFlagInto
	}
	meta, err := appendCPMeta(localCPManifest, cpFlags, peerName, dstPath, rootName)
	if err != nil {
		return nil, false, err
	}
	hc, _, err := lc.OpenStream(ctx, peer.OpCP, 0, meta, nil)
	if err != nil {
		return nil, false, err
	}
	defer hc.Close()
	stopCtx := context.AfterFunc(ctx, func() { _ = hc.Close() })
	defer stopCtx()
	op, _, payload, err := readFSFrame(hc)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if errors.Is(err, io.EOF) {
			return nil, false, io.ErrUnexpectedEOF
		}
		return nil, false, err
	}
	if op != localCPData || len(payload) < 1 || payload[0]&^manifestRespTruncated != 0 {
		return nil, false, errors.New("malformed local manifest reply")
	}
	return payload[1:], payload[0]&manifestRespTruncated != 0, nil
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

func pushTarStream(ctx context.Context, lc *peer.LocalClient, cpFlags uint8, dstPeer, dstPath string, writeBody func(context.Context, io.Writer) error) error {
	meta, err := appendCPMeta(localCPPut, cpFlags, dstPeer, dstPath)
	if err != nil {
		return err
	}
	hc, _, err := lc.OpenStream(ctx, peer.OpCP, 0, meta, nil)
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
	werr := writeBody(wctx, tw)
	if werr != nil && tw.err == nil {
		select {
		case res := <-stCh:
			if res.err == nil && res.st != peer.StatusOK {
				return &peer.RPCError{Status: res.st, Msg: res.msg}
			}
		default:
			_ = hc.Close()
			<-stCh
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
		return res.err
	}
	return nil
}

// PushReader streams raw bytes from r to dstPeer:dstPath through lc.
func PushReader(ctx context.Context, lc *peer.LocalClient, r io.Reader, dstPeer, dstPath string, opts CopyOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entryName := path.Base(dstPath)
	if entryName == "" || entryName == "." || entryName == "/" {
		return fmt.Errorf("invalid destination path %q", dstPath)
	}
	if opts.IntoDir {
		return fmt.Errorf("stdin: dst %q is a directory", dstPath)
	}
	return pushTarStream(ctx, lc, localCPFlagRaw, dstPeer, dstPath, func(wctx context.Context, w io.Writer) error {
		if err := wctx.Err(); err != nil {
			return err
		}
		type readRes struct {
			n   int
			err error
		}
		buf := make([]byte, localCPChunkSize)
		next := make(chan struct{}, 1)
		resCh := make(chan readRes, 1)
		done := make(chan struct{})
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				select {
				case <-next:
				case <-done:
					return
				}
				if wctx.Err() != nil {
					return
				}
				n, rerr := r.Read(buf)
				select {
				case resCh <- readRes{n: n, err: rerr}:
				case <-done:
					return
				}
				if rerr != nil {
					return
				}
			}
		}()
		inRead := false
		defer func() {
			close(done)
			select {
			case <-readerDone:
				return
			default:
			}
			if !inRead {
				<-readerDone
				return
			}
			if dl, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok && dl.SetReadDeadline(time.Now()) == nil {
				<-readerDone
				_ = dl.SetReadDeadline(time.Time{})
			}
		}()
		for {
			if err := wctx.Err(); err != nil {
				return err
			}
			inRead = true
			next <- struct{}{}
			select {
			case c := <-resCh:
				inRead = false
				if c.n > 0 {
					if _, werr := w.Write(buf[:c.n]); werr != nil {
						return werr
					}
				}
				if c.err != nil {
					if errors.Is(c.err, io.EOF) {
						return nil
					}
					return c.err
				}
			case <-wctx.Done():
				return wctx.Err()
			}
		}
	})
}

// Push copies local paths srcs to dstPeer:dstPath over a tar stream through lc.
func Push(ctx context.Context, lc *peer.LocalClient, srcs []string, dstPeer, dstPath string, opts CopyOptions) error {
	infos := make([]os.FileInfo, len(srcs))
	for i, src := range srcs {
		var (
			fi  os.FileInfo
			err error
		)
		if opts.Recursive {
			fi, err = os.Lstat(src)
		} else {
			fi, err = os.Stat(src)
		}
		if err != nil {
			return err
		}
		if !opts.Recursive {
			if fi.IsDir() {
				return fmt.Errorf("omitting directory %q (use -r)", src)
			}
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("%s: not a regular file", src)
			}
		}
		infos[i] = fi
	}

	var mergedSkip map[string]tarSkipMeta
	if opts.Update {
		warnedTrunc := false
		fetchSkip := func(rootName string, recursive bool) (map[string]tarSkipMeta, error) {
			raw, trunc, err := fetchManifest(ctx, lc, dstPeer, dstPath, rootName, recursive, opts.IntoDir)
			if err != nil {
				return nil, err
			}
			if trunc && !warnedTrunc {
				warnedTrunc = true
				opts.warn(skipManifestTruncatedWarn)
			}
			return decodeTarSkipManifest(raw)
		}
		regCount, dirCount := 0, 0
		singleReg := ""
		for i, src := range srcs {
			if infos[i].Mode().IsRegular() {
				regCount++
				singleReg = src
			} else if infos[i].IsDir() {
				dirCount++
			}
		}
		var regSkip map[string]tarSkipMeta
		if regCount > 0 {
			rootName := ""
			if regCount == 1 && dirCount == 0 {
				rootName = filepath.Base(singleReg)
			}
			var err error
			regSkip, err = fetchSkip(rootName, false)
			if err != nil {
				return err
			}
		}
		var filtered []string
		for i, src := range srcs {
			fi := infos[i]
			if fi.Mode().IsRegular() {
				if ent, ok := regSkip[filepath.Base(src)]; ok && ent.match(fi.Size(), fi.ModTime()) {
					continue
				}
			} else if fi.IsDir() {
				absSrc, err := filepath.Abs(src)
				if err != nil {
					return err
				}
				skipMap, err := fetchSkip(localTarRootName(absSrc), true)
				if err != nil {
					return err
				}
				if len(skipMap) > 0 {
					if mergedSkip == nil {
						mergedSkip = make(map[string]tarSkipMeta, len(skipMap))
					}
					for k, v := range skipMap {
						mergedSkip[k] = v
					}
				}
			}
			filtered = append(filtered, src)
		}
		srcs = filtered
		if len(srcs) == 0 {
			return nil
		}
	}

	var cpFlags uint8
	if opts.IntoDir {
		cpFlags |= localCPFlagInto
	}
	if opts.Update {
		cpFlags |= localCPFlagSkip
	}
	return pushTarStream(ctx, lc, cpFlags, dstPeer, dstPath, func(_ context.Context, w io.Writer) error {
		return writeLocalTar(w, srcs, opts.Recursive, tarOptions{
			SkipSend: tarSkipFunc(mergedSkip),
		})
	})
}

func pullTarStream(ctx context.Context, lc *peer.LocalClient, cpFlags uint8, srcPeer, srcPath string, manifest []byte, consume func(io.Reader) error) error {
	meta, err := appendCPMeta(localCPGet, cpFlags, srcPeer, srcPath)
	if err != nil {
		return err
	}
	hc, _, err := lc.OpenStream(ctx, peer.OpCP, 0, meta, manifest)
	if err != nil {
		return err
	}
	defer hc.Close()
	stopCtx := context.AfterFunc(ctx, func() { _ = hc.Close() })
	defer stopCtx()

	sr := newLocalStreamReader(hc)
	cerr := consume(sr)
	if cerr == nil {
		if _, derr := io.Copy(io.Discard, sr); derr != nil {
			cerr = derr
		}
	} else if !sr.eof {
		_, _ = io.CopyN(io.Discard, sr, 64<<10)
	}
	if sr.rpcErr != nil {
		return sr.rpcErr
	}
	if cerr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return cerr
}

// PullWriter streams the contents of srcPeer:srcPath to w through lc.
func PullWriter(ctx context.Context, lc *peer.LocalClient, srcPeer, srcPath string, w io.Writer) error {
	return pullTarStream(ctx, lc, 0, srcPeer, srcPath, nil, func(r io.Reader) error {
		return extractSingleTarToWriter(r, w, srcPath)
	})
}

// Pull copies srcPeer:srcPath to local path dstLocal over a tar stream through lc.
func Pull(ctx context.Context, lc *peer.LocalClient, srcPeer, srcPath, dstLocal string, opts CopyOptions) error {
	var cpFlags uint8
	intoDir := opts.IntoDir || strings.HasSuffix(dstLocal, "/") || strings.HasSuffix(dstLocal, string(filepath.Separator))
	if opts.Recursive {
		cpFlags |= localCPFlagRecursive
	}
	var existingFI os.FileInfo
	if fi, err := os.Stat(dstLocal); err == nil {
		existingFI = fi
		if fi.IsDir() {
			intoDir = true
		}
	}
	if !opts.Recursive && !intoDir {
		if resolved, err := filepath.EvalSymlinks(dstLocal); err == nil {
			dstLocal = resolved
		}
	}
	var manifest []byte
	if opts.Update {
		var trunc bool
		manifest, trunc = buildLocalTarSkipManifest(dstLocal, srcPath, opts.Recursive, intoDir)
		if trunc {
			opts.warn(skipManifestTruncatedWarn)
		}
	}
	return pullTarStream(ctx, lc, cpFlags, srcPeer, srcPath, manifest, func(r io.Reader) error {
		if !opts.Recursive && existingFI != nil && !existingFI.IsDir() && !existingFI.Mode().IsRegular() {
			f, err := os.OpenFile(dstLocal, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			err = extractSingleTarToWriter(r, f, srcPath)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			return err
		}
		return extractLocalTar(r, dstLocal, intoDir, !opts.Recursive, tarRootName(srcPath), tarOptions{
			SkipUnchanged: opts.Update,
		})
	})
}

// Send streams srcPeer:srcPath directly to dstPeer:dstPath through lc.
func Send(ctx context.Context, lc *peer.LocalClient, srcPeer, srcPath, dstPeer, dstPath string, opts CopyOptions) error {
	var manifest []byte
	if opts.Update {
		var trunc bool
		var err error
		manifest, trunc, err = fetchManifest(ctx, lc, dstPeer, dstPath, tarRootName(srcPath), opts.Recursive, opts.IntoDir)
		if err != nil {
			return err
		}
		if trunc {
			opts.warn(skipManifestTruncatedWarn)
		}
	}
	var cpFlags uint8
	if opts.Recursive {
		cpFlags |= localCPFlagRecursive
	}
	if opts.IntoDir {
		cpFlags |= localCPFlagInto
	}
	if opts.Update {
		cpFlags |= localCPFlagSkip
	}
	meta, err := appendCPMeta(localCPSend, cpFlags, srcPeer, srcPath, dstPeer, dstPath)
	if err != nil {
		return err
	}
	shc, _, err := lc.OpenStream(ctx, peer.OpCP, 0, meta, manifest)
	if err != nil {
		return err
	}
	defer shc.Close()
	stopCtx := context.AfterFunc(ctx, func() { _ = shc.Close() })
	defer stopCtx()

	st, msg, rerr := readLocalCPStatus(shc)
	if rerr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(rerr, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return rerr
	}
	if st != peer.StatusOK {
		return &peer.RPCError{Status: st, Msg: msg}
	}
	return nil
}
