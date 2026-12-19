import Darwin
import Foundation

func waitReap(_ pid: pid_t) -> Int32 {
    var st: Int32 = 0
    while waitpid(pid, &st, 0) < 0 {
        if errno == EINTR { continue }
        return -1
    }
    return decodeWaitStatus(st)
}

func testCloexecAndPipeStdin() throws {
    let extraFD = open("/dev/null", O_RDONLY)
    check(extraFD >= 0, "open /dev/null failed")
    defer { close(extraFD) }

    let (inR, inW) = try makePipe()
    let (outR, outW) = try makePipe()
    let pid = try spawnProcess(
        argv: ["/bin/sh", "-c", "cat; if [ -e /dev/fd/\(extraFD) ]; then echo LEAK; fi"],
        stdin: .pipe(inR),
        output: .mergedPipe(outW)
    )
    close(inR)
    close(outW)

    writeAllFD(inW, "hello-pipe")
    close(inW)

    let out = readAllString(outR)
    close(outR)
    let code = waitReap(pid)
    check(code == 0 && out == "hello-pipe", "cloexec/pipe = (\(code), \(out.debugDescription))")
}

func testInheritAndDevNullStdin() throws {
    let savedStdin = dup(STDIN_FILENO)
    check(savedStdin >= 0, "dup stdin failed")
    defer {
        _ = dup2(savedStdin, STDIN_FILENO)
        close(savedStdin)
    }

    let (inR, inW) = try makePipe()
    check(dup2(inR, STDIN_FILENO) == STDIN_FILENO, "dup2 stdin failed")
    close(inR)

    let (outR, outW) = try makePipe()
    let pid = try spawnProcess(argv: ["/bin/cat"], stdin: .inherit, output: .mergedPipe(outW))
    close(outW)
    writeAllFD(inW, "inherited-ok")
    close(inW)
    let out = readAllString(outR)
    close(outR)
    check(waitReap(pid) == 0 && out == "inherited-ok", "inherit out = \(out.debugDescription)")

    let (nullR, nullW) = try makePipe()
    let pidNull = try spawnProcess(argv: ["/bin/cat"], stdin: .devNull, output: .mergedPipe(nullW))
    close(nullW)
    let nullOut = readAllData(nullR)
    close(nullR)
    check(waitReap(pidNull) == 0 && nullOut.isEmpty, "devNull = \(nullOut.count) bytes")
}

func testSetsidAndSigdef() throws {
    signal(SIGTERM, SIG_IGN)
    let (outR, outW) = try makePipe()
    let pid = try spawnProcess(
        argv: ["/bin/sh", "-c", "printf '%d' \"$$\"; kill -TERM $$"],
        stdin: .devNull,
        output: .mergedPipe(outW)
    )
    close(outW)
    let out = readAllString(outR)
    close(outR)
    let code = waitReap(pid)
    check(out == "\(pid)", "child pid = \(out), want \(pid)")
    check(code == 128 + SIGTERM, "SIGTERM reset exit = \(code), want \(128 + SIGTERM)")
}

func testDispatchShellRejectsInvalidInput() {
    do {
        try dispatchShell(command: "true", input: Data(repeating: 0x41, count: 64), maxBytes: 32)
        check(false, "expected EMSGSIZE error")
    } catch {}
    do {
        try dispatchShell(command: "   ", input: Data())
        check(false, "expected EINVAL for blank command")
    } catch {}
}

func testDispatchShellPipelineAndEnv() throws {
    signal(SIGPIPE, SIG_IGN)
    try withTempDir("show-shell-pipe") { tmpDir in
        let binDir = tmpDir + "/bin"
        try FileManager.default.createDirectory(atPath: binDir, withIntermediateDirectories: true)
        let tool = binDir + "/custom_probe"
        try "#!/bin/sh\ntr a-z A-Z\n".write(toFile: tool, atomically: true, encoding: .utf8)
        check(chmod(tool, 0o755) == 0, "chmod custom_probe")

        let pipeFifo = tmpDir + "/pipe_done"
        let pipeOut = tmpDir + "/pipe_out"
        check(mkfifo(pipeFifo, 0o600) == 0, "mkfifo pipe_done")
        try dispatchShell(
            command: "custom_probe | cat > '\(pipeOut)'; printf '%s' \"$MARKER\" > '\(pipeFifo)'",
            input: Data("hello-pipe".utf8),
            envOverrides: ["PATH": "\(binDir):/usr/bin:/bin", "MARKER": "ok"]
        )
        let pfd = open(pipeFifo, O_RDONLY)
        check(pfd >= 0, "open pipeFifo")
        let marker = readAllString(pfd)
        close(pfd)
        check(marker == "ok", "marker = \(marker)")
        let gotPipe = try String(contentsOfFile: pipeOut, encoding: .utf8)
        check(gotPipe == "HELLO-PIPE", "gotPipe = \(gotPipe.debugDescription)")
    }
}

func testDispatchShellConcurrentPayloads() throws {
    signal(SIGPIPE, SIG_IGN)
    try withTempDir("show-shell-conc") { tmpDir in
        let big = String(repeating: "한글-async-line\n", count: 8000)
        var fifos: [String] = []
        var outs: [String] = []
        for i in 0..<4 {
            let f = tmpDir + "/done\(i)"
            let o = tmpDir + "/out\(i)"
            check(mkfifo(f, 0o600) == 0, "mkfifo done\(i)")
            fifos.append(f)
            outs.append(o)
            let payload = (i == 0) ? Data() : Data(big.utf8)
            let cmd = (i == 1)
                ? "printf ok > '\(f)'"
                : "cat > '\(o)'; printf ok > '\(f)'"
            try dispatchShell(command: cmd, input: payload)
        }

        for i in 0..<4 {
            let fd = open(fifos[i], O_RDONLY)
            check(fd >= 0, "open fifo \(i)")
            let s = readAllString(fd)
            close(fd)
            check(s == "ok", "fifo \(i) = \(s)")
            if i == 0 {
                let got = try String(contentsOfFile: outs[i], encoding: .utf8)
                check(got.isEmpty, "empty input output = \(got.count)")
            } else if i >= 2 {
                let got = try String(contentsOfFile: outs[i], encoding: .utf8)
                check(got == big, "concurrent payload \(i) mismatch")
            }
        }
    }
}

func testDispatchShellOnFailure() throws {
    signal(SIGPIPE, SIG_IGN)
    try withTempDir("show-shell-fail") { tmpDir in
        let failSema = DispatchSemaphore(value: 0)
        var failCode: Int32 = 0
        var failErr = ""
        try dispatchShell(command: "printf 'no match\\n' >&2; exit 7", input: Data()) { code, err in
            failCode = code
            failErr = err
            failSema.signal()
        }
        let failOK = failSema.wait(timeout: .now() + 2.0) == .success
        check(failOK && failCode == 7 && failErr == "no match\n", "onFailure = (\(failOK), \(failCode), \(failErr.debugDescription))")

        let okFifo = tmpDir + "/ok_done"
        check(mkfifo(okFifo, 0o600) == 0, "mkfifo ok_done")
        var unexpectedFail = false
        try dispatchShell(command: "printf 'warn\\n' >&2; printf ok > '\(okFifo)'", input: Data()) { _, _ in
            unexpectedFail = true
        }
        let okFD = open(okFifo, O_RDONLY)
        check(okFD >= 0 && readAllString(okFD) == "ok", "ok_done fifo")
        if okFD >= 0 { close(okFD) }
        check(!unexpectedFail, "exit 0 should not invoke onFailure")
    }
}

func testSpawnAndDispatchShellCwd() throws {
    signal(SIGPIPE, SIG_IGN)
    try withTempDir("show-shell-cwd") { tmpDir in
        let subDir = tmpDir + "/work sub"
        try FileManager.default.createDirectory(atPath: subDir, withIntermediateDirectories: true)
        let beforeCwd = FileManager.default.currentDirectoryPath
        let (cwdR, cwdW) = try makePipe()
        let cwdPID = try spawnProcess(
            argv: ["/bin/sh", "-c", "printf '%s|%s' \"$(pwd -P)\" \"$PWD\""],
            stdin: .devNull,
            output: .mergedPipe(cwdW),
            cwd: subDir
        )
        close(cwdW)
        let cwdOut = readAllString(cwdR)
        close(cwdR)
        let wantRealSub: String = {
            guard let rp = realpath(subDir, nil) else { return subDir }
            defer { free(rp) }
            return String(cString: rp)
        }()
        check(
            waitReap(cwdPID) == 0 && cwdOut == "\(wantRealSub)|\(subDir)",
            "spawnProcess cwd = \(cwdOut.debugDescription), want \(wantRealSub)|\(subDir)"
        )
        check(FileManager.default.currentDirectoryPath == beforeCwd, "parent cwd mutated")

        let cwdFifo = tmpDir + "/cwd_done"
        check(mkfifo(cwdFifo, 0o600) == 0, "mkfifo cwd_done")
        let cfd = open(cwdFifo, O_RDONLY | O_NONBLOCK)
        check(cfd >= 0, "open cwdFifo")
        defer { if cfd >= 0 { close(cfd) } }
        try dispatchShell(
            command: "printf '%s|%s' \"$(pwd -P)\" \"$PWD\" > '\(cwdFifo)'",
            input: Data(),
            cwd: subDir
        )
        var pfdPoll = pollfd(fd: cfd, events: Int16(POLLIN), revents: 0)
        let ready = poll(&pfdPoll, 1, 2000)
        check(ready > 0, "poll cwdFifo timed out")
        if ready > 0 {
            let flags = fcntl(cfd, F_GETFL)
            if flags >= 0 { _ = fcntl(cfd, F_SETFL, flags & ~O_NONBLOCK) }
            let shellCwdOut = readAllString(cfd)
            check(shellCwdOut == "\(wantRealSub)|\(subDir)", "dispatchShell cwd = \(shellCwdOut.debugDescription)")
        }

        do {
            _ = try spawnProcess(argv: ["/usr/bin/true"], stdin: .devNull, output: .devNull, cwd: tmpDir + "/missing-dir")
            check(false, "expected error for missing cwd")
        } catch {}
    }
}

@main
struct CommonTest {
    static func main() {
        do {
            try testCloexecAndPipeStdin()
            try testInheritAndDevNullStdin()
            try testSetsidAndSigdef()
            testDispatchShellRejectsInvalidInput()
            try testDispatchShellPipelineAndEnv()
            try testDispatchShellConcurrentPayloads()
            try testDispatchShellOnFailure()
            try testSpawnAndDispatchShellCwd()
        } catch {
            fputs("FAIL uncaught error: \(error)\n", stderr)
            failures += 1
        }
        if failures > 0 {
            fputs("common_test: \(failures) failure(s)\n", stderr)
            exit(1)
        }
        print("common_test: PASS")
    }
}
