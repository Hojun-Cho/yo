import Darwin
import Foundation

var failures = 0

func check(_ cond: Bool, _ msg: String, file: StaticString = #file, line: UInt = #line) {
    if !cond {
        fputs("FAIL \(file):\(line): \(msg)\n", stderr)
        failures += 1
    }
}

func withTempDir(_ prefix: String, _ body: (String) throws -> Void) throws {
    let dir = NSTemporaryDirectory() + "\(prefix)-\(getpid())-\(UUID().uuidString)"
    try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
    defer { try? FileManager.default.removeItem(atPath: dir) }
    try body(dir)
}

func readAllData(_ fd: Int32) -> Data {
    var out = Data()
    var buf = [UInt8](repeating: 0, count: 4096)
    while true {
        let n = read(fd, &buf, buf.count)
        if n > 0 {
            out.append(contentsOf: buf[0..<n])
        } else if n < 0 && errno == EINTR {
            continue
        } else {
            return out
        }
    }
}

func readAllString(_ fd: Int32) -> String {
    String(decoding: readAllData(fd), as: UTF8.self)
}

// Observes exit of an arbitrary PID via EVFILT_PROC without racing launchd zombie reaping.
func awaitProcessExit(_ pid: pid_t, timeoutMs: Int = 2000) -> Bool {
    let kq = kqueue()
    guard kq >= 0 else { return false }
    defer { close(kq) }
    var reg = Darwin.kevent(
        ident: UInt(pid),
        filter: Int16(EVFILT_PROC),
        flags: UInt16(EV_ADD | EV_ONESHOT),
        fflags: UInt32(NOTE_EXIT),
        data: 0,
        udata: nil
    )
    while true {
        if kevent(kq, &reg, 1, nil, 0, nil) == 0 {
            break
        }
        if errno == EINTR { continue }
        return errno == ESRCH
    }
    var ev = Darwin.kevent()
    var ts = timespec(tv_sec: timeoutMs / 1000, tv_nsec: (timeoutMs % 1000) * 1_000_000)
    while true {
        let n = kevent(kq, nil, 0, &ev, 1, &ts)
        if n < 0 && errno == EINTR { continue }
        return n == 1
    }
}
