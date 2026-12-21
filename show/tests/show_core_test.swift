import Darwin
import Foundation

func testCLI() {
    for flag in ["-h", "-help", "--help"] {
        let act = try? parseShowArgs([flag], envClick: nil, stdinTTY: true)
        check(act == .help, "parseShowArgs([\(flag)]) = \(String(describing: act)), want .help")
    }

    let r1 = try? parseShowArgs(
        ["-q", "-t=My\tTitle\nLine", "-w", "/tmp", "-l", "42", "--", "-dash", "arg"],
        envClick: "show -q plumb",
        stdinTTY: true
    )
    check(
        r1 == .run(ShowOpts(
            quiet: true,
            title: "My Title Line",
            clickCmd: "show -q plumb",
            wdir: "/tmp",
            line: LineRange(start: 42, end: 42),
            argv: ["-dash", "arg"]
        )),
        "r1 = \(String(describing: r1))"
    )

    // Bare '-' explicitly reads stdin even on a TTY (matching to, yo open, plumb); '-- -' executes '-'
    let rDash = try? parseShowArgs(["-q", "-"], envClick: "  yo open  ", stdinTTY: false)
    check(
        rDash == .run(ShowOpts(quiet: true, title: "show", clickCmd: "yo open", wdir: nil, line: nil, argv: [])),
        "rDash = \(String(describing: rDash))"
    )
    let rDashTTY = try? parseShowArgs(["-"], envClick: nil, stdinTTY: true)
    check(
        rDashTTY == .run(ShowOpts(quiet: false, title: "show", clickCmd: "plumb", wdir: nil, line: nil, argv: [])),
        "rDashTTY = \(String(describing: rDashTTY))"
    )
    let rQuietDashTTY = try? parseShowArgs(["-q", "-"], envClick: nil, stdinTTY: true)
    check(
        rQuietDashTTY == .run(ShowOpts(quiet: true, title: "show", clickCmd: "plumb", wdir: nil, line: nil, argv: [])),
        "rQuietDashTTY = \(String(describing: rQuietDashTTY))"
    )
    let rAfterDash = try? parseShowArgs(["--", "-"], envClick: nil, stdinTTY: true)
    check(
        rAfterDash == .run(ShowOpts(quiet: false, title: "-", clickCmd: "plumb", wdir: nil, line: nil, argv: ["-"])),
        "rAfterDash = \(String(describing: rAfterDash))"
    )

    let rDisabled = try? parseShowArgs(["ls"], envClick: "   ", stdinTTY: true)
    check(
        rDisabled == .run(ShowOpts(quiet: false, title: "ls", clickCmd: nil, wdir: nil, line: nil, argv: ["ls"])),
        "rDisabled = \(String(describing: rDisabled))"
    )

    let r3 = try? parseShowArgs(["ls", "-q", "-t", "x"], envClick: "", stdinTTY: true)
    check(
        r3 == .run(ShowOpts(quiet: false, title: "ls -q -t x", clickCmd: nil, wdir: nil, line: nil, argv: ["ls", "-q", "-t", "x"])),
        "r3 = \(String(describing: r3))"
    )

    let badCases: [([String], Bool)] = [
        ([], true),
        (["-q"], true),
        (["--"], true),
        (["-x"], false),
        (["-q=1"], false),
        (["-h=1"], false),
        (["-t"], false),
        (["-t", "   "], false),
        (["-w", "   "], false),
        (["-l"], false),
        (["-l", "   "], false),
    ]
    for (args, tty) in badCases {
        do {
            let got = try parseShowArgs(args, envClick: nil, stdinTTY: tty)
            check(false, "expected UsageError for \(args), got \(got)")
        } catch is UsageError {} catch {
            check(false, "unexpected error: \(error)")
        }
    }
}

func testLineRangeAndTilde() {
    let doc = "first\nsecond\r\n한글 line 3\n\nfifth"
    func single(_ n: Int) -> TextSpan? {
        lineUTF16Selection(in: doc, range: LineRange(start: n, end: n)).map {
            TextSpan(location: $0.location, length: $0.length)
        }
    }
    check(single(0) == nil, "line 0 nil")
    check(single(1) == TextSpan(location: 0, length: 5), "line 1")
    check(single(2) == TextSpan(location: 6, length: 6), "line 2 CRLF trimmed")
    check(single(3) == TextSpan(location: 14, length: 9), "line 3")
    check(single(4) == TextSpan(location: 24, length: 0), "line 4 empty")
    check(single(5) == TextSpan(location: 25, length: 5), "line 5")
    check(single(6) == nil, "line 6 OOB")
    check(lineUTF16Selection(in: "only\n", range: LineRange(start: 2, end: 2)) == nil, "trailing newline has no line 2")
    check(
        lineUTF16Selection(in: "", range: LineRange(start: 1, end: 1))
            == LineSelection(location: 0, startLineLength: 0, length: 0),
        "empty line 1"
    )
    check(lineUTF16Selection(in: doc, range: LineRange(start: 4, end: 2)) == nil, "reversed range nil")

    check(
        lineUTF16Selection(in: doc, range: LineRange(start: 1, end: 3))
            == LineSelection(location: 0, startLineLength: 5, length: 23),
        "lines 1..3"
    )
    check(
        lineUTF16Selection(in: doc, range: LineRange(start: 3, end: 4))
            == LineSelection(location: 14, startLineLength: 9, length: 10),
        "lines 3..4 ending on empty"
    )
    check(
        lineUTF16Selection(in: doc, range: LineRange(start: 4, end: 5))
            == LineSelection(location: 24, startLineLength: 0, length: 6),
        "lines 4..5 starting on empty"
    )
    check(
        lineUTF16Selection(in: doc, range: LineRange(start: 3, end: 99))
            == LineSelection(location: 14, startLineLength: 9, length: 16),
        "clamp past EOF no trailing newline"
    )
    check(
        lineUTF16Selection(in: "a\r\nb\r\n", range: LineRange(start: 1, end: 99))
            == LineSelection(location: 0, startLineLength: 1, length: 4),
        "CRLF range clamped at trailing newline"
    )
    check(
        lineUTF16Selection(in: "only\n", range: LineRange(start: 1, end: 5))
            == LineSelection(location: 0, startLineLength: 4, length: 4),
        "single line with trailing newline clamped"
    )
    check(
        lineUTF16Selection(in: "only\n", range: LineRange(start: 2, end: 5)) == nil,
        "start past EOF with trailing newline nil"
    )
    // Non-BMP UTF-16 surrogate pair (\u{10000} = 2 UTF-16 code units).
    check(
        lineUTF16Selection(in: "\u{10000}a\nb\u{10000}\nc", range: LineRange(start: 1, end: 2))
            == LineSelection(location: 0, startLineLength: 3, length: 7),
        "non-BMP surrogate pair UTF-16 span"
    )
    check(
        lineUTF16Selection(in: "\u{10000}a\nb\u{10000}\nc", range: LineRange(start: 2, end: 3))
            == LineSelection(location: 4, startLineLength: 3, length: 5),
        "non-BMP surrogate pair offset"
    )

    check(expandTilde("~", home: "/Users/me") == "/Users/me", "tilde home")
    check(expandTilde("~/a/b", home: "/Users/me") == "/Users/me/a/b", "tilde subpath")
    check(expandTilde("~other", home: "/Users/me") == "~other", "non-slash tilde untouched")
}

func testMachineQuietExitZeroNeverShows() {
    var m = ShowMachine(quiet: true, hasChild: true)
    check(m.step(.pipeEOF) == [], "q pipeEOF before exit")
    check(m.step(.childExited(code: 0)) == [.exit(0)], "q exit 0")
}

func testMachineQuietGrandchildOutputShowsWindow() {
    var m = ShowMachine(quiet: true, hasChild: true)
    check(m.step(.childExited(code: 0)) == [], "q exit 0 while pipe open")
    check(m.step(.output(bytes: 3)) == [.showWindow, .updateTitle], "byte maps window")
    check(formatShowStatus(state: m.state, truncated: false) == "[pipe open]", "pipe open status")
    check(m.step(.pipeEOF) == [.updateTitle, .scrollToTarget], "pipeEOF -> idle(0)")
    check(formatShowStatus(state: m.state, truncated: false) == "", "idle 0 status")
}

func testMachineQuietNonZeroExitShowsWindow() {
    var m = ShowMachine(quiet: true, hasChild: true)
    check(m.step(.pipeEOF) == [], "q pipeEOF")
    check(m.step(.childExited(code: 1)) == [.showWindow, .updateTitle, .scrollToTarget], "q exit 1 shows window")
    check(formatShowStatus(state: m.state, truncated: false) == "[exit 1]", "idle 1 status")
    check(m.step(.dismiss) == [.hideWindow, .exit(1)], "dismiss returns child exit 1")
}

func testMachineDismissAndSignalKillGroup() {
    var m = ShowMachine(quiet: false, hasChild: true)
    check(m.step(.dismiss) == [.hideWindow, .killGroup, .exit(130)], "dismiss kills group")
    check(m.step(.signal) == [], "done ignores late events")

    var m2 = ShowMachine(quiet: true, hasChild: true)
    check(m2.step(.signal) == [.killGroup, .exit(130)], "pending signal kills group")
}

func testMachinePipeLifecycle() {
    var m1 = ShowMachine(quiet: true, hasChild: false)
    check(m1.step(.pipeEOF) == [.exit(0)], "empty pipe -q exits 0")

    var m2 = ShowMachine(quiet: false, hasChild: false)
    check(m2.step(.dismiss) == [.hideWindow, .exit(0)], "pipe dismiss exits 0")

    var m3 = ShowMachine(quiet: false, hasChild: false)
    check(m3.step(.pipeEOF) == [.updateTitle, .scrollToTarget], "pipe EOF -> idle")
    check(m3.step(.signal) == [.hideWindow, .exit(130)], "idle signal exits 130")
}

func testOutputBufferUTF8() {
    let sample = "hi é 한글 \u{10000} ok"
    let bytes = Array(sample.utf8)
    var buf = OutputBuffer(maxBytes: 1024)
    var decoded = ""
    for b in bytes { decoded += buf.append([b]) }
    decoded += buf.finish()
    check(decoded == sample && !buf.truncated && buf.storedBytes == bytes.count, "utf8 round-trip = \(decoded.debugDescription)")

    // NUL byte replaced with U+FFFD
    var bufNul = OutputBuffer(maxBytes: 64)
    let nulOut = bufNul.append([0x61, 0x00, 0x62]) + bufNul.finish()
    check(nulOut == "a\u{FFFD}b", "nul = \(nulOut.debugDescription)")

    // Truncation at exact rune boundary and mid-rune
    let hangul = Array("a한글".utf8)
    var buf3 = OutputBuffer(maxBytes: 4)
    check(buf3.append(hangul) == "a한" && buf3.truncated && buf3.finish() == "", "exact rune cap")
    var buf4 = OutputBuffer(maxBytes: 3)
    check(buf4.append(hangul) == "a\u{FFFD}" && buf4.truncated && buf4.finish() == "", "mid-rune cap")
}

func testExtractClickText() {
    let text = "see main.go:42:10 (https://example.com/a_(b)) 한글 \u{10000}foo"
    let u16 = text.utf16
    func offset(_ sub: String) -> Int {
        u16.distance(from: u16.startIndex, to: text.range(of: sub)!.lowerBound)
    }

    check(extractClickText(in: text, utf16Index: offset("go:42"), selection: TextSpan(location: 0, length: 0))?.text == "main.go:42:10", "go:42")
    check(extractClickText(in: text, utf16Index: offset("example"), selection: TextSpan(location: 0, length: 0))?.text == "(https://example.com/a_(b))", "raw token")
    check(extractClickText(in: text, utf16Index: offset("글"), selection: TextSpan(location: 0, length: 0))?.text == "한글", "hangul")
    let pairOff = offset("\u{10000}")
    check(extractClickText(in: text, utf16Index: pairOff + 1, selection: TextSpan(location: 0, length: 0))?.text == "\u{10000}foo", "low surrogate")

    let selLoc = offset("https://")
    let selLen = "https://example.com/a_(b)".utf16.count
    check(extractClickText(in: text, utf16Index: selLoc + 4, selection: TextSpan(location: selLoc, length: selLen))?.text == "https://example.com/a_(b)", "inside selection")
    check(extractClickText(in: text, utf16Index: offset("한글"), selection: TextSpan(location: selLoc, length: selLen))?.text == "한글", "outside selection")
    check(extractClickText(in: text, utf16Index: 3, selection: TextSpan(location: 0, length: 0)) == nil, "whitespace")
    check(extractClickText(in: text, utf16Index: 0, selection: TextSpan(location: NSNotFound, length: 1))?.text == "see", "NSNotFound selection")
    check(extractClickText(in: text, utf16Index: pairOff, selection: TextSpan(location: pairOff, length: 1)) == nil, "half surrogate selection")
    check(extractClickText(in: "", utf16Index: 0, selection: TextSpan(location: 0, length: 0)) == nil, "empty")
}

func testFormatTitleAndPanelFrame() {
    check(formatShowStatus(state: .pending(.pipe), truncated: false) == "", "pending status empty")
    check(formatShowStatus(state: .done(code: 1), truncated: false) == "", "done status empty")
    check(formatShowStatus(state: .idle(code: 0), truncated: false) == "", "idle 0 status empty")
    check(formatShowStatus(state: .streaming(.pipe), truncated: false) == "[reading]", "reading status")
    check(formatShowStatus(state: .streaming(.child(.running)), truncated: false) == "[running]", "running status")
    check(formatShowStatus(state: .streaming(.child(.pipeClosed)), truncated: false) == "[running]", "pipeClosed status")
    check(formatShowStatus(state: .streaming(.child(.exited(0))), truncated: false) == "[pipe open]", "exited 0 pipe open status")
    check(formatShowStatus(state: .idle(code: 1), truncated: true) == "[exit 1, truncated]", "idle 1 trunc status")
    check(formatShowStatus(state: .streaming(.child(.exited(2))), truncated: false) == "[exit 2, pipe open]", "exited pipe open status")

    let vis = ShowRect(x: 0, y: 30, width: 1440, height: 870)
    for cursor in [ShowPoint(x: 400, y: 600), ShowPoint(x: 1435, y: 35), ShowPoint(x: 5, y: 895)] {
        let r = computePanelFrame(cursor: cursor, visible: vis)
        check(r.minX >= vis.minX && r.maxX <= vis.maxX && r.minY >= vis.minY && r.maxY <= vis.maxY, "frame \(r) outside \(vis)")
    }
    let vis2 = ShowRect(x: 1920, y: 0, width: 2560, height: 1410)
    let r2 = computePanelFrame(cursor: ShowPoint(x: 2400, y: 900), visible: vis2)
    check(r2.minX >= vis2.minX && r2.maxX <= vis2.maxX && r2.minY >= vis2.minY && r2.maxY <= vis2.maxY, "secondary screen frame \(r2)")
}

func testShowAddrGolden() throws {
    let goldenText = try String(contentsOfFile: "../testdata/show_addr.txt", encoding: .utf8)
    var count = 0
    for (idx, lineSub) in goldenText.split(separator: "\n", omittingEmptySubsequences: false).enumerated() {
        let line = String(lineSub)
        if line.isEmpty || line.hasPrefix("#") { continue }
        let parts = line.split(separator: "\t", omittingEmptySubsequences: false).map(String.init)
        count += 1
        if parts.count == 2 && parts[1] == "!" {
            do {
                let got = try parseShowArgs(["-l", parts[0], "ls"], envClick: nil, stdinTTY: false)
                check(false, "golden line \(idx + 1): expected UsageError for -l \(parts[0].debugDescription), got \(got)")
            } catch is UsageError {} catch {
                check(false, "golden line \(idx + 1): unexpected error for -l \(parts[0].debugDescription): \(error)")
            }
            continue
        }
        check(parts.count == 3, "golden line \(idx + 1): malformed row \(line.debugDescription)")
        guard parts.count == 3, let start = Int(parts[1]), let end = Int(parts[2]) else { continue }
        let want = LineRange(start: start, end: end)
        let got = try? parseShowArgs(["-l", parts[0], "ls"], envClick: "", stdinTTY: true)
        check(
            got == .run(ShowOpts(quiet: false, title: "ls", clickCmd: nil, wdir: nil, line: want, argv: ["ls"])),
            "golden line \(idx + 1): -l \(parts[0].debugDescription) = \(String(describing: got)), want \(want)"
        )
    }
    check(count > 0, "show_addr golden table has cases")
}

@main
struct ShowCoreTest {
    static func main() {
        do {
            testCLI()
            try testShowAddrGolden()
            testLineRangeAndTilde()
            testMachineQuietExitZeroNeverShows()
            testMachineQuietGrandchildOutputShowsWindow()
            testMachineQuietNonZeroExitShowsWindow()
            testMachineDismissAndSignalKillGroup()
            testMachinePipeLifecycle()
            testOutputBufferUTF8()
            testExtractClickText()
            testFormatTitleAndPanelFrame()
        } catch {
            fputs("FAIL uncaught error: \(error)\n", stderr)
            failures += 1
        }

        if failures > 0 {
            fputs("show_core_test: \(failures) failure(s)\n", stderr)
            exit(1)
        }
        print("show_core_test: PASS")
    }
}
