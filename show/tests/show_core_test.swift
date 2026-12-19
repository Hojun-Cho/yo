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
            line: 42,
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
        (["-l", "0"], false),
        (["-l", "-3"], false),
        (["-l", "abc"], false),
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
    check(lineUTF16Range(in: doc, line: 0) == nil, "line 0 nil")
    check(lineUTF16Range(in: doc, line: 1) == TextSpan(location: 0, length: 5), "line 1")
    check(lineUTF16Range(in: doc, line: 2) == TextSpan(location: 6, length: 6), "line 2 CRLF trimmed")
    check(lineUTF16Range(in: doc, line: 3) == TextSpan(location: 14, length: 9), "line 3")
    check(lineUTF16Range(in: doc, line: 4) == TextSpan(location: 24, length: 0), "line 4 empty")
    check(lineUTF16Range(in: doc, line: 5) == TextSpan(location: 25, length: 5), "line 5")
    check(lineUTF16Range(in: doc, line: 6) == nil, "line 6 OOB")
    check(lineUTF16Range(in: "only\n", line: 2) == nil, "trailing newline has no line 2")
    check(lineUTF16Range(in: "", line: 1) == TextSpan(location: 0, length: 0), "empty line 1")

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
    let sample = "hi é 한글 🚀 ok"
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
    let text = "see main.go:42:10 (https://example.com/a_(b)) 한글 🚀foo"
    let u16 = text.utf16
    func offset(_ sub: String) -> Int {
        u16.distance(from: u16.startIndex, to: text.range(of: sub)!.lowerBound)
    }

    check(extractClickText(in: text, utf16Index: offset("go:42"), selection: TextSpan(location: 0, length: 0))?.text == "main.go:42:10", "go:42")
    check(extractClickText(in: text, utf16Index: offset("example"), selection: TextSpan(location: 0, length: 0))?.text == "(https://example.com/a_(b))", "raw token")
    check(extractClickText(in: text, utf16Index: offset("글"), selection: TextSpan(location: 0, length: 0))?.text == "한글", "hangul")
    let rocketOff = offset("🚀")
    check(extractClickText(in: text, utf16Index: rocketOff + 1, selection: TextSpan(location: 0, length: 0))?.text == "🚀foo", "low surrogate")

    let selLoc = offset("https://")
    let selLen = "https://example.com/a_(b)".utf16.count
    check(extractClickText(in: text, utf16Index: selLoc + 4, selection: TextSpan(location: selLoc, length: selLen))?.text == "https://example.com/a_(b)", "inside selection")
    check(extractClickText(in: text, utf16Index: offset("한글"), selection: TextSpan(location: selLoc, length: selLen))?.text == "한글", "outside selection")
    check(extractClickText(in: text, utf16Index: 3, selection: TextSpan(location: 0, length: 0)) == nil, "whitespace")
    check(extractClickText(in: text, utf16Index: 0, selection: TextSpan(location: NSNotFound, length: 1))?.text == "see", "NSNotFound selection")
    check(extractClickText(in: text, utf16Index: rocketOff, selection: TextSpan(location: rocketOff, length: 1)) == nil, "half surrogate selection")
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

    let w = 760.0
    let h = 480.0
    let lay = computeShowChromeLayout(width: w, height: h)
    check(lay.body.minX > 0 && lay.body.maxX < w && lay.body.minY > 0 && lay.tagBar.maxY < h, "chrome inset inside outer border")
    check(lay.body.maxY == lay.tagBar.minY && lay.body.minX == lay.tagBar.minX && lay.body.width == lay.tagBar.width, "body and tagBar partition inner area")
    check(lay.divider.minY == lay.tagBar.minY && lay.divider.maxY <= lay.tagBar.maxY, "divider sits at bottom of tagBar")
    check(
        lay.closeBox.width > 0 && lay.closeBox.height > 0
            && lay.closeBox.minX >= lay.tagBar.minX && lay.closeBox.maxX <= lay.tagBar.maxX
            && lay.closeBox.minY >= lay.divider.maxY && lay.closeBox.maxY <= lay.tagBar.maxY,
        "closeBox inside tagBar above divider"
    )
    check(
        lay.headerText.minX > lay.closeBox.maxX && lay.headerText.maxX <= lay.tagBar.maxX
            && lay.headerText.minY == lay.divider.maxY && lay.headerText.maxY == lay.tagBar.maxY,
        "headerText right of closeBox above divider"
    )

    let boxMid = ShowPoint(x: (lay.closeBox.minX + lay.closeBox.maxX) / 2.0, y: (lay.closeBox.minY + lay.closeBox.maxY) / 2.0)
    check(showChromeHit(at: boxMid, layout: lay) == .closeBox, "hit closeBox center")
    check(showChromeHit(at: ShowPoint(x: lay.headerText.minX + 20.0, y: boxMid.y), layout: lay) == .tagBar, "hit tagBar title area")
    check(showChromeHit(at: ShowPoint(x: w / 2.0, y: lay.body.minY + 40.0), layout: lay) == nil, "body returns nil")
    check(showChromeHit(at: ShowPoint(x: 1.0, y: boxMid.y), layout: lay) == nil, "left border returns nil")
    check(showChromeHit(at: ShowPoint(x: w / 2.0, y: h - 1.0), layout: lay) == nil, "top border returns nil")
    check(showChromeHit(at: ShowPoint(x: -5.0, y: boxMid.y), layout: lay) == nil, "outside left returns nil")
}

@main
struct ShowCoreTest {
    static func main() {
        testCLI()
        testLineRangeAndTilde()
        testMachineQuietExitZeroNeverShows()
        testMachineQuietGrandchildOutputShowsWindow()
        testMachineQuietNonZeroExitShowsWindow()
        testMachineDismissAndSignalKillGroup()
        testMachinePipeLifecycle()
        testOutputBufferUTF8()
        testExtractClickText()
        testFormatTitleAndPanelFrame()

        if failures > 0 {
            fputs("show_core_test: \(failures) failure(s)\n", stderr)
            exit(1)
        }
        print("show_core_test: PASS")
    }
}
