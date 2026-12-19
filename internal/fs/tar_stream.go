package fs

import (
	"bufio"
	"cmp"
	"compress/flate"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func bulkHandshake(conn net.Conn, br *bufio.Reader, op byte, req fsMsg) error {
	_ = conn.SetWriteDeadline(time.Now().Add(fsHeaderTimeout))
	werr := writeFSFrame(conn, op, 1, req)
	_ = conn.SetWriteDeadline(time.Time{})
	if werr != nil {
		return werr
	}
	_ = conn.SetReadDeadline(time.Now().Add(fsHeaderTimeout))
	rop, _, pl, rerr := readFSFrame(br)
	_ = conn.SetReadDeadline(time.Time{})
	if rerr != nil {
		return rerr
	}
	if rop == fsOpError {
		return decodeFSError(pl)
	}
	if rop != op {
		return fsErrf(fsErrIO, "unexpected bulk reply op %d", rop)
	}
	return nil
}

type tarPutWriter struct {
	conn       net.Conn
	bw         *bufio.Writer
	fw         *flate.Writer
	dst        io.Writer
	commitDone chan error
}

func startTarPut(conn net.Conn, br *bufio.Reader, w io.Writer, compress bool, onEarlyErr func()) *tarPutWriter {
	commitDone := make(chan error, 1)
	go func() {
		op, _, pl, err := readFSFrame(br)
		if err == nil {
			switch op {
			case fsOpTarPut:
			case fsOpError:
				err = decodeFSError(pl)
			default:
				err = fsErrf(fsErrIO, "unexpected tar commit op %d", op)
			}
		}
		if err != nil && onEarlyErr != nil {
			onEarlyErr()
		}
		commitDone <- err
	}()
	bw := bufio.NewWriterSize(w, 128<<10)
	pw := &tarPutWriter{
		conn:       conn,
		bw:         bw,
		dst:        bw,
		commitDone: commitDone,
	}
	if compress {
		pw.fw, _ = flate.NewWriter(bw, flate.BestSpeed)
		pw.dst = pw.fw
	}
	return pw
}

func (p *tarPutWriter) Write(b []byte) (int, error) {
	return p.dst.Write(b)
}

func (p *tarPutWriter) close(ctx context.Context, writeErr error) error {
	if writeErr == nil {
		if p.fw != nil {
			writeErr = p.fw.Close()
		}
		if berr := p.bw.Flush(); writeErr == nil {
			writeErr = berr
		}
	}
	if writeErr == nil {
		sys.CloseWrite(p.conn)
	}
	readWait := fsBulkStallTimeout
	if writeErr != nil {
		readWait = 250 * time.Millisecond
	}
	_ = p.conn.SetReadDeadline(time.Now().Add(readWait))
	var err2 error
	select {
	case err2 = <-p.commitDone:
	case <-ctx.Done():
		err2 = ctx.Err()
	}
	if writeErr != nil {
		_, cerrIsFS := errors.AsType[*fsError](writeErr)
		_, err2IsFS := errors.AsType[*fsError](err2)
		if cerrIsFS || err2 == nil || !err2IsFS {
			err2 = writeErr
		}
	}
	return err2
}

func (t *fsTarget) serveTarGet(bw *bufio.Writer, tag uint32, payload []byte) error {
	d := fsDec{b: payload}
	p := d.str()
	flags := d.u8()
	var (
		rp      string
		fi      os.FileInfo
		skipMap map[string]tarSkipMeta
		err     error
	)
	if d.err != nil || flags&^(tarFlagMode|tarFlagHaveManifest) != 0 {
		err = errMalformedReq
	} else {
		recursive := flags&tarFlagMode != 0
		if flags&tarFlagHaveManifest != 0 {
			skipMap, err = parseTarSkipManifest(&d, true)
		}
		if err == nil && len(d.b) != 0 {
			err = errMalformedReq
		}
		if err == nil {
			rp, err = t.resolve(p)
		}
		if err == nil && t.isVirtualDriveRoot(rp) {
			err = fsErrf(fsErrPerm, "cannot archive Windows drive root %q; specify a drive such as /c", p)
		}
		if err == nil {
			if recursive {
				fi, err = t.lstat(rp)
			} else {
				fi, err = t.stat(rp)
			}
		}
		if err == nil {
			_, err = fsAttrOf(fi)
		}
		if err == nil && !recursive && fi.IsDir() {
			err = fsErrf(fsErrIsDir, "remote path %q is a directory (use -r)", p)
		}
	}
	if err != nil {
		if werr := writeFSFrame(bw, fsOpError, tag, fsErrorMsg(err)); werr != nil {
			return werr
		}
		return bw.Flush()
	}
	if err := writeFSFrame(bw, fsOpTarGet, tag, nil); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	fw, _ := flate.NewWriter(bw, flate.BestSpeed)
	werr := t.writeTarEntries(fw, []tarSrc{{
		rp:       rp,
		name:     tarRootName(p),
		hideBase: t.hideBase(p, rp),
		fi:       fi,
	}}, tarOptions{SkipSend: tarSkipFunc(skipMap)})
	return cmp.Or(werr, fw.Close(), bw.Flush())
}

func (t *fsTarget) serveTarPut(r io.Reader, bw *bufio.Writer, tag uint32, payload []byte) error {
	d := fsDec{b: payload}
	dst := d.str()
	flags := d.u8()
	var (
		base          string
		strip         bool
		skipUnchanged bool
		rawFile       bool
		err           error
	)
	if !d.done() || flags&^(tarFlagMode|tarFlagSkipUnchanged|tarFlagRawFile) != 0 {
		err = errMalformedReq
	} else if flags&tarFlagRawFile != 0 && flags&(tarFlagMode|tarFlagSkipUnchanged) != 0 {
		err = fsErrf(fsErrInval, "raw file put cannot combine directory or skip flags")
	} else if rd, rerr := t.resolve(dst); rerr != nil {
		err = rerr
	} else if t.isVirtualDriveRoot(rd) {
		err = fsErrf(fsErrPerm, "cannot write to Windows drive root %q; specify a drive such as /c", dst)
	} else {
		base, strip, err = t.tarDest(rd, flags&tarFlagMode != 0)
		skipUnchanged = flags&tarFlagSkipUnchanged != 0
		rawFile = flags&tarFlagRawFile != 0
		if err == nil && rawFile && !strip {
			err = fsErrf(fsErrIsDir, "%s: is a directory", dst)
		}
	}
	if err != nil {
		if werr := writeFSFrame(bw, fsOpError, tag, fsErrorMsg(err)); werr != nil {
			return werr
		}
		return bw.Flush()
	}
	if err := writeFSFrame(bw, fsOpTarPut, tag, nil); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	fr := flate.NewReader(r)
	defer fr.Close()
	var xerr error
	if rawFile {
		xerr = t.extractRawFile(fr, base)
	} else {
		mode := tarExtractMultiRoot
		if strip {
			mode = tarExtractRename
		}
		xerr = t.extractTar(fr, base, mode, "", tarOptions{SkipUnchanged: skipUnchanged})
		if xerr == nil {
			const maxTarTrailer = 16 << 10
			n, rerr := io.CopyN(io.Discard, fr, maxTarTrailer+1)
			switch {
			case rerr != nil && !errors.Is(rerr, io.EOF):
				xerr = rerr
			case n > maxTarTrailer:
				xerr = fsErrf(fsErrInval, "unexpected trailing data after tar EOF")
			}
		}
	}
	if xerr != nil {
		if err := writeFSFrame(bw, fsOpError, tag, fsErrorMsg(xerr)); err != nil {
			return err
		}
	} else {
		if err := writeFSFrame(bw, fsOpTarPut, tag, nil); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func (t *fsTarget) extractRawFile(r io.Reader, dst string) error {
	if !t.local && t.isHiddenFullPath(dst) {
		return fsErrf(fsErrNoEnt, "%s: no such file or directory", filepath.Base(dst))
	}
	if err := t.checkExistingDir(filepath.Dir(dst)); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(dst)
	perm := os.FileMode(0o644)
	if fi, lerr := root.Lstat(name); lerr == nil {
		if fi.IsDir() {
			return fsErrf(fsErrIsDir, "%s: is a directory", name)
		}
		if fi.Mode().IsRegular() {
			perm = fi.Mode().Perm()
		}
	}
	copyBuf := make([]byte, tarCopyBufSize)
	tmp, err := stageRootFile(root, name, r, perm, time.Time{}, copyBuf)
	if err != nil {
		return err
	}
	pc := pendingCommit{root: root, tmp: tmp, dst: name}
	return pc.commit()
}
