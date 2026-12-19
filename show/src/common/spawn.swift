import Darwin
import Dispatch
import Foundation

typealias KEvent = Darwin.kevent

let noteExitFlags: UInt32 = UInt32(NOTE_EXIT) | UInt32(NOTE_EXITSTATUS)

enum SpawnStdin {
    case devNull
    case inherit
    case pipe(Int32)
}

enum SpawnOutput {
    case devNull
    case mergedPipe(Int32)
    case stderrPipe(Int32)
}

struct PosixError: Error, CustomStringConvertible {
    let op: String
    let code: Int32

    var description: String {
        if let msg = strerror(code) {
            return "\(op): \(String(cString: msg))"
        }
        return "\(op): errno \(code)"
    }
}

func isBlankString(_ s: String) -> Bool {
    s.unicodeScalars.allSatisfy(\.properties.isWhitespace)
}

func trimSpaceTab(_ s: Substring) -> Substring {
    let scalars = s.unicodeScalars
    var lo = scalars.startIndex
    var hi = scalars.endIndex
    while lo < hi && (scalars[lo] == " " || scalars[lo] == "\t") {
        lo = scalars.index(after: lo)
    }
    while hi > lo {
        let prev = scalars.index(before: hi)
        if scalars[prev] == " " || scalars[prev] == "\t" {
            hi = prev
        } else {
            break
        }
    }
    return s[lo..<hi]
}

func firstNonBlankLine(_ s: String) -> String? {
    for raw in s.split(whereSeparator: { $0 == "\n" || $0 == "\r" }) {
        let trimmed = String(trimSpaceTab(raw))
        if !trimmed.isEmpty { return trimmed }
    }
    return nil
}

// Ensures fds 0..2 are bound so internal kqueue/pipe fds never collide with stdio.
// Returns true iff STDIN_FILENO was open before this call.
@discardableResult
func ensureStdioOpen() -> Bool {
    let stdinWasOpen = (fcntl(STDIN_FILENO, F_GETFD) >= 0)
    for fd: Int32 in [STDIN_FILENO, STDOUT_FILENO, STDERR_FILENO] {
        if fcntl(fd, F_GETFD) < 0 && errno == EBADF {
            let mode = (fd == STDIN_FILENO) ? O_RDONLY : O_WRONLY
            let opened = open("/dev/null", mode)
            if opened >= 0 && opened != fd {
                _ = dup2(opened, fd)
                close(opened)
            }
        }
    }
    return stdinWasOpen
}

func makePipe() throws -> (read: Int32, write: Int32) {
    var fds: [Int32] = [-1, -1]
    if pipe(&fds) != 0 {
        throw PosixError(op: "pipe", code: errno)
    }
    if fcntl(fds[0], F_SETFD, FD_CLOEXEC) != 0 || fcntl(fds[1], F_SETFD, FD_CLOEXEC) != 0 {
        let err = errno
        close(fds[0])
        close(fds[1])
        throw PosixError(op: "fcntl(FD_CLOEXEC)", code: err)
    }
    return (fds[0], fds[1])
}

func setNonBlocking(_ fd: Int32) throws {
    let flags = fcntl(fd, F_GETFL)
    if flags < 0 {
        throw PosixError(op: "fcntl(F_GETFL)", code: errno)
    }
    if fcntl(fd, F_SETFL, flags | O_NONBLOCK) != 0 {
        throw PosixError(op: "fcntl(F_SETFL)", code: errno)
    }
}

private func addBindFD(_ fa: inout posix_spawn_file_actions_t?, from src: Int32, to dst: Int32) -> Int32 {
    if src == dst {
        // POSIX_SPAWN_CLOEXEC_DEFAULT closes dst unless explicitly inherited.
        return posix_spawn_file_actions_addinherit_np(&fa, dst)
    }
    return posix_spawn_file_actions_adddup2(&fa, src, dst)
}

func spawnProcess(
    argv: [String],
    stdin: SpawnStdin,
    output: SpawnOutput,
    envOverrides: [String: String] = [:],
    cwd: String? = nil
) throws -> pid_t {
    guard let prog = argv.first, !prog.isEmpty else {
        throw PosixError(op: "spawn", code: EINVAL)
    }

    var attr: posix_spawnattr_t?
    var rc = posix_spawnattr_init(&attr)
    if rc != 0 { throw PosixError(op: "posix_spawnattr_init", code: rc) }
    defer { posix_spawnattr_destroy(&attr) }

    let flags = Int16(
        POSIX_SPAWN_SETSID
            | POSIX_SPAWN_CLOEXEC_DEFAULT
            | POSIX_SPAWN_SETSIGDEF
            | POSIX_SPAWN_SETSIGMASK
    )
    rc = posix_spawnattr_setflags(&attr, flags)
    if rc != 0 { throw PosixError(op: "posix_spawnattr_setflags", code: rc) }

    var sigdef = sigset_t()
    sigemptyset(&sigdef)
    sigaddset(&sigdef, SIGINT)
    sigaddset(&sigdef, SIGTERM)
    sigaddset(&sigdef, SIGQUIT)
    sigaddset(&sigdef, SIGPIPE)
    sigaddset(&sigdef, SIGHUP)
    sigaddset(&sigdef, SIGCHLD)
    rc = posix_spawnattr_setsigdefault(&attr, &sigdef)
    if rc != 0 { throw PosixError(op: "posix_spawnattr_setsigdefault", code: rc) }

    var sigmask = sigset_t()
    sigemptyset(&sigmask)
    rc = posix_spawnattr_setsigmask(&attr, &sigmask)
    if rc != 0 { throw PosixError(op: "posix_spawnattr_setsigmask", code: rc) }

    var fa: posix_spawn_file_actions_t?
    rc = posix_spawn_file_actions_init(&fa)
    if rc != 0 { throw PosixError(op: "posix_spawn_file_actions_init", code: rc) }
    defer { posix_spawn_file_actions_destroy(&fa) }

    switch stdin {
    case .devNull:
        rc = posix_spawn_file_actions_addopen(&fa, STDIN_FILENO, "/dev/null", O_RDONLY, 0)
    case .inherit:
        rc = posix_spawn_file_actions_addinherit_np(&fa, STDIN_FILENO)
    case .pipe(let fd):
        rc = addBindFD(&fa, from: fd, to: STDIN_FILENO)
    }
    if rc != 0 { throw PosixError(op: "posix_spawn_file_actions(stdin)", code: rc) }

    switch output {
    case .devNull:
        rc = posix_spawn_file_actions_addopen(&fa, STDOUT_FILENO, "/dev/null", O_WRONLY, 0)
        if rc == 0 {
            rc = posix_spawn_file_actions_addopen(&fa, STDERR_FILENO, "/dev/null", O_WRONLY, 0)
        }
    case .mergedPipe(let fd):
        rc = addBindFD(&fa, from: fd, to: STDOUT_FILENO)
        if rc == 0 {
            rc = addBindFD(&fa, from: fd, to: STDERR_FILENO)
        }
    case .stderrPipe(let fd):
        rc = posix_spawn_file_actions_addopen(&fa, STDOUT_FILENO, "/dev/null", O_WRONLY, 0)
        if rc == 0 {
            rc = addBindFD(&fa, from: fd, to: STDERR_FILENO)
        }
    }
    if rc != 0 { throw PosixError(op: "posix_spawn_file_actions(output)", code: rc) }

    let dir = (cwd?.isEmpty == false) ? cwd : nil
    if let dir = dir {
        if #available(macOS 26, *) {
            rc = posix_spawn_file_actions_addchdir(&fa, dir)
        } else {
            rc = posix_spawn_file_actions_addchdir_np(&fa, dir)
        }
        if rc != 0 { throw PosixError(op: "posix_spawn_file_actions(chdir)", code: rc) }
    }

    var cargs: [UnsafeMutablePointer<CChar>?] = []
    cargs.reserveCapacity(argv.count + 1)
    defer { for p in cargs { free(p) } }
    for arg in argv {
        guard let dup = strdup(arg) else {
            throw PosixError(op: "strdup", code: ENOMEM)
        }
        cargs.append(dup)
    }
    cargs.append(nil)

    var pid: pid_t = 0
    if envOverrides.isEmpty && dir == nil {
        rc = posix_spawnp(&pid, prog, &fa, &attr, &cargs, environ)
    } else {
        var merged = ProcessInfo.processInfo.environment
        if let dir = dir {
            merged["PWD"] = dir
        }
        for (k, v) in envOverrides {
            merged[k] = v
        }
        var cenv: [UnsafeMutablePointer<CChar>?] = []
        cenv.reserveCapacity(merged.count + 1)
        defer { for p in cenv { free(p) } }
        for (k, v) in merged {
            guard let dup = strdup("\(k)=\(v)") else {
                throw PosixError(op: "strdup", code: ENOMEM)
            }
            cenv.append(dup)
        }
        cenv.append(nil)
        rc = posix_spawnp(&pid, prog, &fa, &attr, &cargs, &cenv)
    }
    if rc != 0 {
        throw PosixError(op: "exec \(prog)", code: rc)
    }
    return pid
}

func decodeWaitStatus(_ status: Int32) -> Int32 {
    let sig = status & 0x7f
    if sig == 0 {
        return (status >> 8) & 0xff
    }
    return 128 + sig
}

func keventRegister(
    _ kq: Int32,
    ident: UInt,
    filter: Int16,
    flags: UInt16,
    fflags: UInt32 = 0,
    data: Int = 0
) throws {
    var ev = KEvent(ident: ident, filter: filter, flags: flags, fflags: fflags, data: data, udata: nil)
    while true {
        if kevent(kq, &ev, 1, nil, 0, nil) == 0 {
            return
        }
        if errno == EINTR { continue }
        throw PosixError(op: "kevent", code: errno)
    }
}

func writeAllFD(_ fd: Int32, _ data: Data) {
    var off = 0
    data.withUnsafeBytes { raw in
        guard let base = raw.baseAddress else { return }
        while off < data.count {
            let n = write(fd, base.advanced(by: off), data.count - off)
            if n > 0 {
                off += n
            } else if n < 0 && errno == EINTR {
                continue
            } else {
                return
            }
        }
    }
}

func writeAllFD(_ fd: Int32, _ s: String) {
    writeAllFD(fd, Data(s.utf8))
}

private let shellWriteQueue = DispatchQueue(label: "common.shell-write", qos: .utility)

// Spawns a detached `/bin/sh -c` child, feeds stdin non-blockingly, and reaps exit via kqueue.
// When `onFailure` is set, captures up to 4 KiB of stderr and reports non-zero exit codes.
func dispatchShell(
    command: String,
    input: Data,
    maxBytes: Int = 4 << 20,
    envOverrides: [String: String] = [:],
    cwd: String? = nil,
    onFailure: ((Int32, String) -> Void)? = nil
) throws {
    guard !isBlankString(command) else {
        throw PosixError(op: "dispatchShell", code: EINVAL)
    }
    guard input.count <= maxBytes else {
        throw PosixError(op: "input exceeds limit", code: EMSGSIZE)
    }
    let (inR, inW) = try makePipe()
    if !input.isEmpty {
        do {
            try setNonBlocking(inW)
        } catch {
            close(inR)
            close(inW)
            throw error
        }
    }

    var errR: Int32 = -1
    var errW: Int32 = -1
    let outputMode: SpawnOutput
    if onFailure != nil {
        do {
            (errR, errW) = try makePipe()
            try setNonBlocking(errR)
        } catch {
            close(inR)
            close(inW)
            if errR >= 0 { close(errR) }
            if errW >= 0 { close(errW) }
            throw error
        }
        outputMode = .stderrPipe(errW)
    } else {
        outputMode = .devNull
    }

    let pid: pid_t
    do {
        pid = try spawnProcess(
            argv: ["/bin/sh", "-c", command],
            stdin: .pipe(inR),
            output: outputMode,
            envOverrides: envOverrides,
            cwd: cwd
        )
    } catch {
        close(inR)
        close(inW)
        if errR >= 0 { close(errR) }
        if errW >= 0 { close(errW) }
        throw error
    }
    close(inR)
    if errW >= 0 { close(errW) }

    var finalizeErr: (() -> String)?
    if errR >= 0 {
        let fd = errR
        let errMaxBytes = 4096
        var errBuf = Data()
        var errClosed = false
        let errSrc = DispatchSource.makeReadSource(fileDescriptor: fd, queue: shellWriteQueue)
        errSrc.setCancelHandler { close(fd) }
        func drainErr() {
            guard !errClosed else { return }
            var chunk = [UInt8](repeating: 0, count: 1024)
            while true {
                let n = read(fd, &chunk, chunk.count)
                if n > 0 {
                    let rem = errMaxBytes - errBuf.count
                    if rem > 0 { errBuf.append(contentsOf: chunk[0..<min(n, rem)]) }
                } else if n < 0 && errno == EINTR {
                    continue
                } else if n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK) {
                    return
                } else {
                    errClosed = true
                    errSrc.setEventHandler(handler: nil)
                    errSrc.cancel()
                    return
                }
            }
        }
        errSrc.setEventHandler { drainErr() }
        errSrc.resume()
        finalizeErr = {
            drainErr()
            if !errClosed {
                errClosed = true
                errSrc.setEventHandler(handler: nil)
                errSrc.cancel()
            }
            return String(decoding: errBuf, as: UTF8.self)
        }
    }

    let procSrc = DispatchSource.makeProcessSource(identifier: pid, eventMask: .exit, queue: shellWriteQueue)
    procSrc.setEventHandler {
        var st: Int32 = 0
        while waitpid(pid, &st, 0) < 0 && errno == EINTR {}
        let code = decodeWaitStatus(st)
        if let closeErr = finalizeErr {
            let errText = closeErr()
            if code != 0, let cb = onFailure {
                cb(code, errText)
            }
        }
        procSrc.setEventHandler(handler: nil)
        procSrc.cancel()
    }
    procSrc.resume()

    if input.isEmpty {
        close(inW)
        return
    }

    var off = 0
    let writeSrc = DispatchSource.makeWriteSource(fileDescriptor: inW, queue: shellWriteQueue)
    writeSrc.setCancelHandler { close(inW) }
    writeSrc.setEventHandler {
        input.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            while off < input.count {
                let n = write(inW, base.advanced(by: off), input.count - off)
                if n > 0 {
                    off += n
                } else if n < 0 && errno == EINTR {
                    continue
                } else if n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK) {
                    return
                } else {
                    writeSrc.setEventHandler(handler: nil)
                    writeSrc.cancel()
                    return
                }
            }
            writeSrc.setEventHandler(handler: nil)
            writeSrc.cancel()
        }
    }
    writeSrc.resume()
}
