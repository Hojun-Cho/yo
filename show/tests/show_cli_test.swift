import Darwin
import Foundation

let showBin = FileManager.default.currentDirectoryPath + "/build/show"

func runShow(args: [String], stdinText: String? = nil) throws -> (code: Int32, out: String, err: String) {
    let proc = Process()
    proc.executableURL = URL(fileURLWithPath: showBin)
    proc.arguments = args

    let outPipe = Pipe()
    let errPipe = Pipe()
    proc.standardOutput = outPipe
    proc.standardError = errPipe

    var inPipe: Pipe?
    if stdinText != nil {
        let p = Pipe()
        proc.standardInput = p
        inPipe = p
    } else {
        proc.standardInput = FileHandle.nullDevice
    }

    try proc.run()
    if let txt = stdinText, let p = inPipe {
        if !txt.isEmpty {
            p.fileHandleForWriting.write(Data(txt.utf8))
        }
        try? p.fileHandleForWriting.close()
    }

    let outData = outPipe.fileHandleForReading.readDataToEndOfFile()
    let errData = errPipe.fileHandleForReading.readDataToEndOfFile()
    proc.waitUntilExit()
    return (proc.terminationStatus, String(decoding: outData, as: UTF8.self), String(decoding: errData, as: UTF8.self))
}

func testBasicCLI() throws {
    let h = try runShow(args: ["-h"])
    check(h.code == 0 && h.out.contains("usage: show"), "-h = (\(h.code), \(h.out))")

    let bad = try runShow(args: ["-z"])
    check(bad.code == 2 && !bad.err.isEmpty, "-z = (\(bad.code), \(bad.err))")

    let ok = try runShow(args: ["-q", "/usr/bin/true"])
    check(ok.code == 0 && ok.out.isEmpty && ok.err.isEmpty, "-q true = (\(ok.code), \(ok.err))")

    let emptyPipe = try runShow(args: ["-q"], stdinText: "")
    check(emptyPipe.code == 0, "empty pipe -q = \(emptyPipe.code)")

    let dashStdin = try runShow(args: ["-q", "-"], stdinText: "")
    check(dashStdin.code == 0, "show -q - = \(dashStdin.code)")

    let devNull = try runShow(args: ["-q"], stdinText: nil)
    check(devNull.code == 0 && devNull.err.isEmpty, "devNull -q = (\(devNull.code), \(devNull.err))")

    let missing = try runShow(args: ["-q", "__no_such_show_binary__"])
    check(missing.code == 1 && !missing.err.isEmpty, "missing cmd = (\(missing.code), \(missing.err))")

    let piped = try runShow(args: ["-q", "/bin/sh", "-c", "test \"$(cat)\" = 'hello-world'"], stdinText: "hello-world")
    check(piped.code == 0, "piped stdin through -q = \(piped.code)")
}

func testStdinAndWdir() throws {
    try withTempDir("show-cli-stdin") { tmpDir in
        // Empty regular file
        let emptyFile = tmpDir + "/empty.txt"
        FileManager.default.createFile(atPath: emptyFile, contents: Data())
        let ffd = open(emptyFile, O_RDONLY)
        check(ffd >= 0, "open empty file")
        let pid1 = try spawnProcess(argv: [showBin, "-q"], stdin: .pipe(ffd), output: .devNull)
        close(ffd)
        var st: Int32 = 0
        while waitpid(pid1, &st, 0) < 0 && errno == EINTR {}
        check(decodeWaitStatus(st) == 0, "empty regular file exit = \(decodeWaitStatus(st))")

        // Closed stdin (<&-) in pipe and command modes
        for cmd in ["'\(showBin)' -q <&-", "'\(showBin)' -q /usr/bin/true <&-"] {
            let p = try spawnProcess(argv: ["/bin/sh", "-c", cmd], stdin: .devNull, output: .devNull)
            while waitpid(p, &st, 0) < 0 && errno == EINTR {}
            check(decodeWaitStatus(st) == 0, "closed stdin (\(cmd)) exit = \(decodeWaitStatus(st))")
        }

        // Pipe mode restores caller's O_NONBLOCK flag on shared stdin open file description
        let (pR, pW) = try makePipe()
        close(pW)
        check((fcntl(pR, F_GETFL) & O_NONBLOCK) == 0, "pipe starts blocking")
        let pidPipe = try spawnProcess(argv: [showBin, "-q"], stdin: .pipe(pR), output: .devNull)
        while waitpid(pidPipe, &st, 0) < 0 && errno == EINTR {}
        let afterFlags = fcntl(pR, F_GETFL)
        close(pR)
        check(decodeWaitStatus(st) == 0 && (afterFlags & O_NONBLOCK) == 0, "O_NONBLOCK leaked onto stdin pipe")

        // -w sets working directory; nonexistent -w exits 1; bad -l exits 2
        var realBuf = [CChar](repeating: 0, count: Int(PATH_MAX))
        let expectedDir = realpath(tmpDir, &realBuf).map { String(cString: $0) } ?? tmpDir
        let rWdir = try runShow(args: ["-q", "-w", tmpDir, "/bin/sh", "-c", "test \"$(pwd -P)\" = '\(expectedDir)'"])
        check(rWdir.code == 0, "-w dir = (\(rWdir.code), \(rWdir.err))")

        let linkDir = tmpDir + "/link"
        try FileManager.default.createSymbolicLink(atPath: linkDir, withDestinationPath: tmpDir)
        let wantLogical = URL(fileURLWithPath: linkDir).standardized.path
        let rWdirLink = try runShow(args: ["-q", "-w", linkDir, "/bin/sh", "-c", "test \"$PWD\" = '\(wantLogical)'"])
        check(rWdirLink.code == 0, "-w symlink PWD = (\(rWdirLink.code), \(rWdirLink.err))")

        let rBadWdir = try runShow(args: ["-q", "-w", tmpDir + "/nonexistent", "/usr/bin/true"])
        check(rBadWdir.code == 1 && !rBadWdir.err.isEmpty, "bad -w = (\(rBadWdir.code), \(rBadWdir.err))")

        let rBadLine = try runShow(args: ["-l", "0", "/usr/bin/true"])
        check(rBadLine.code == 2 && !rBadLine.err.isEmpty, "bad -l = (\(rBadLine.code), \(rBadLine.err))")
    }
}

func testExplicitDashOnTTY() throws {
    var master: Int32 = -1
    var slave: Int32 = -1
    check(openpty(&master, &slave, nil, nil, nil) == 0, "openpty failed")
    guard master >= 0 && slave >= 0 else { return }
    defer { close(master); close(slave) }

    // Bare show -q on a TTY fails with usage error (exit 2).
    var st: Int32 = 0
    let pNoArg = try spawnProcess(argv: [showBin, "-q"], stdin: .pipe(slave), output: .devNull)
    while waitpid(pNoArg, &st, 0) < 0 && errno == EINTR {}
    check(decodeWaitStatus(st) == 2, "bare show -q on TTY = \(decodeWaitStatus(st)), want 2")

    // Explicit '-' on a TTY reads stdin over kqueue, exits 0 on EOF, and restores O_NONBLOCK.
    let pDash = try spawnProcess(argv: [showBin, "-q", "-"], stdin: .pipe(slave), output: .devNull)
    var eofByte: UInt8 = 0x04
    _ = write(master, &eofByte, 1)
    while waitpid(pDash, &st, 0) < 0 && errno == EINTR {}
    let afterFlags = fcntl(slave, F_GETFL)
    check(decodeWaitStatus(st) == 0, "show -q - on TTY = \(decodeWaitStatus(st)), want 0")
    check((afterFlags & O_NONBLOCK) == 0, "O_NONBLOCK leaked onto TTY stdin")
}

func testSigtermKillsProcessGroup() throws {
    try withTempDir("show-sigterm") { tmpDir in
        let fifo = tmpDir + "/ready"
        check(mkfifo(fifo, 0o600) == 0, "mkfifo ready")
        let script = "sleep 30 & g=$!; printf '%d\\n' \"$g\" > '\(fifo)'; wait"
        let pid = try spawnProcess(argv: [showBin, "-q", "/bin/sh", "-c", script], stdin: .devNull, output: .devNull)

        let ffd = open(fifo, O_RDONLY)
        check(ffd >= 0, "open ready")
        let gStr = readAllString(ffd).trimmingCharacters(in: .whitespacesAndNewlines)
        close(ffd)
        guard let gpid = pid_t(gStr) else {
            check(false, "bad gpid: \(gStr)")
            _ = kill(pid, SIGKILL)
            _ = waitpid(pid, nil, 0)
            return
        }
        check(kill(gpid, 0) == 0, "grandchild should be running")
        check(kill(pid, SIGTERM) == 0, "send SIGTERM to show")

        var st: Int32 = 0
        while waitpid(pid, &st, 0) < 0 && errno == EINTR {}
        check(decodeWaitStatus(st) == 130, "show SIGTERM exit = \(decodeWaitStatus(st)), want 130")
        check(awaitProcessExit(gpid), "grandchild \(gpid) did not exit after SIGTERM")
    }
}

func testSigtermEscalatesToSigkill() throws {
    try withTempDir("show-sigkill") { tmpDir in
        let fifo = tmpDir + "/ready"
        check(mkfifo(fifo, 0o600) == 0, "mkfifo ready")
        let script = "trap '' TERM; printf '%d\\n' \"$$\" > '\(fifo)'; exec sleep 30"
        let pid = try spawnProcess(argv: [showBin, "-q", "/bin/sh", "-c", script], stdin: .devNull, output: .devNull)

        let ffd = open(fifo, O_RDONLY)
        check(ffd >= 0, "open ready")
        let cStr = readAllString(ffd).trimmingCharacters(in: .whitespacesAndNewlines)
        close(ffd)
        guard let cpid = pid_t(cStr) else {
            check(false, "bad cpid: \(cStr)")
            _ = kill(pid, SIGKILL)
            _ = waitpid(pid, nil, 0)
            return
        }
        check(kill(cpid, 0) == 0, "stubborn child should be running")
        check(kill(pid, SIGTERM) == 0, "send SIGTERM to show (stubborn)")

        var st: Int32 = 0
        while waitpid(pid, &st, 0) < 0 && errno == EINTR {}
        check(decodeWaitStatus(st) == 130, "stubborn show SIGTERM exit = \(decodeWaitStatus(st)), want 130")
        check(awaitProcessExit(cpid), "stubborn child \(cpid) did not exit after SIGKILL escalation")
    }
}

func testExitedChildWithLiveGrandchildSigtermTeardown() throws {
    // Graceful grandchild: leader exits immediately while grandchild holds pipe open;
    // SIGTERM to show gives the grandchild a grace window to run its TERM trap before exiting.
    try withTempDir("show-orphan-grace") { tmpDir in
        let fifo = tmpDir + "/ready"
        let marker = tmpDir + "/graceful"
        check(mkfifo(fifo, 0o600) == 0, "mkfifo ready")
        let grandchild = """
        trap 'sleep 0.04; printf ok > "$1"; exit 0' TERM
        printf '%d %d\\n' "$2" "$$" > "$3"
        sleep 30 & wait $!
        """
        let pid = try spawnProcess(
            argv: [showBin, "-q", "/bin/sh", "-c", "/bin/sh -c \"$1\" _ \"$2\" \"$$\" \"$3\" & exit 0", "_", grandchild, marker, fifo],
            stdin: .devNull,
            output: .devNull
        )

        let ffd = open(fifo, O_RDONLY)
        check(ffd >= 0, "open ready")
        let parts = readAllString(ffd).trimmingCharacters(in: .whitespacesAndNewlines).split(separator: " ")
        close(ffd)
        guard parts.count == 2, let leaderPID = pid_t(parts[0]), let gpid = pid_t(parts[1]) else {
            check(false, "bad pids: \(parts)")
            _ = kill(pid, SIGKILL)
            _ = waitpid(pid, nil, 0)
            return
        }
        check(awaitProcessExit(leaderPID), "child leader \(leaderPID) did not exit")
        check(kill(pid, 0) == 0, "show should stay alive while grandchild holds pipe")
        check(kill(gpid, 0) == 0, "grandchild \(gpid) should be running")
        check(kill(pid, SIGTERM) == 0, "send SIGTERM to show")

        var st: Int32 = 0
        while waitpid(pid, &st, 0) < 0 && errno == EINTR {}
        check(decodeWaitStatus(st) == 130, "exited-child show SIGTERM exit = \(decodeWaitStatus(st)), want 130")
        check(awaitProcessExit(gpid), "graceful grandchild \(gpid) did not exit")
        let gotMarker = try? String(contentsOfFile: marker, encoding: .utf8)
        check(gotMarker == "ok", "grandchild TERM trap marker = \(String(describing: gotMarker)), want \"ok\"")
    }

    // Stubborn grandchild: leader exits immediately while grandchild ignores SIGTERM;
    // show escalates to SIGKILL after the grace window and reaps the leader cleanly.
    try withTempDir("show-orphan-kill") { tmpDir in
        let fifo = tmpDir + "/ready"
        check(mkfifo(fifo, 0o600) == 0, "mkfifo ready")
        let grandchild = """
        trap '' TERM
        printf '%d %d\\n' "$1" "$$" > "$2"
        exec sleep 30
        """
        let pid = try spawnProcess(
            argv: [showBin, "-q", "/bin/sh", "-c", "/bin/sh -c \"$1\" _ \"$$\" \"$2\" & exit 0", "_", grandchild, fifo],
            stdin: .devNull,
            output: .devNull
        )

        let ffd = open(fifo, O_RDONLY)
        check(ffd >= 0, "open ready")
        let parts = readAllString(ffd).trimmingCharacters(in: .whitespacesAndNewlines).split(separator: " ")
        close(ffd)
        guard parts.count == 2, let leaderPID = pid_t(parts[0]), let gpid = pid_t(parts[1]) else {
            check(false, "bad pids: \(parts)")
            _ = kill(pid, SIGKILL)
            _ = waitpid(pid, nil, 0)
            return
        }
        check(awaitProcessExit(leaderPID), "child leader \(leaderPID) did not exit")
        check(kill(pid, 0) == 0, "show should stay alive while stubborn grandchild holds pipe")
        check(kill(gpid, 0) == 0, "stubborn grandchild \(gpid) should be running")
        check(kill(pid, SIGTERM) == 0, "send SIGTERM to show (stubborn grandchild)")

        var st: Int32 = 0
        while waitpid(pid, &st, 0) < 0 && errno == EINTR {}
        check(decodeWaitStatus(st) == 130, "stubborn-grandchild show SIGTERM exit = \(decodeWaitStatus(st)), want 130")
        check(awaitProcessExit(gpid), "stubborn grandchild \(gpid) did not exit after SIGKILL")
    }
}

func testPipeTruncationClosesStdin() throws {
    signal(SIGPIPE, SIG_IGN)
    let (pR, pW) = try makePipe()
    let pid = try spawnProcess(argv: [showBin], stdin: .pipe(pR), output: .devNull)
    close(pR)

    var chunk = [UInt8](repeating: 0x78, count: 65536)
    for i in stride(from: 63, to: chunk.count, by: 64) {
        chunk[i] = 0x0a
    }
    var total = 0
    var sawEPIPE = false
    while total < 16 * 1024 * 1024 {
        let n = chunk.withUnsafeBytes { buf in
            write(pW, buf.baseAddress, buf.count)
        }
        if n > 0 {
            total += n
            continue
        }
        if n < 0 && errno == EINTR {
            continue
        }
        if n < 0 && errno == EPIPE {
            sawEPIPE = true
        }
        break
    }
    close(pW)

    check(sawEPIPE, "expected EPIPE after 4 MiB pipe truncation (wrote \(total) bytes)")
    check(kill(pid, 0) == 0, "show should stay alive after truncating stdin")
    check(kill(pid, SIGTERM) == 0, "send SIGTERM to show after truncation")
    var st: Int32 = 0
    while waitpid(pid, &st, 0) < 0 && errno == EINTR {}
    check(decodeWaitStatus(st) == 130, "truncated show SIGTERM exit = \(decodeWaitStatus(st)), want 130")
}

@main
struct ShowCLITest {
    static func main() {
        do {
            try testBasicCLI()
            try testStdinAndWdir()
            try testExplicitDashOnTTY()
            try testSigtermKillsProcessGroup()
            try testSigtermEscalatesToSigkill()
            try testExitedChildWithLiveGrandchildSigtermTeardown()
            try testPipeTruncationClosesStdin()
        } catch {
            fputs("FAIL uncaught error: \(error)\n", stderr)
            failures += 1
        }
        if failures > 0 {
            fputs("show_cli_test: \(failures) failure(s)\n", stderr)
            exit(1)
        }
        print("show_cli_test: PASS")
    }
}
