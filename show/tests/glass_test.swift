import Carbon.HIToolbox
import Darwin
import Foundation

func testActionsConfigParser() throws {
    let cfgText = "# glass actions\r\n" + """
    FOO=bar baz
    palette opt+space

    p Plumb     plumb
    E Explain   show -t Explain to -e
    c ClipTo    to | yo clip -w
    """

    let cfg = try parseActionsConfig(cfgText)
    check(cfg.env == ["FOO": "bar baz"], "env = \(cfg.env)")
    check(
        cfg.paletteHotkey == HotkeySpec(keyCode: UInt32(kVK_Space), carbonModifiers: UInt32(optionKey), raw: "opt+space"),
        "palette = \(String(describing: cfg.paletteHotkey))"
    )
    check(
        cfg.actions == [
            GlassAction(key: "p", title: "Plumb", command: "plumb"),
            GlassAction(key: "e", title: "Explain", command: "show -t Explain to -e"),
            GlassAction(key: "c", title: "ClipTo", command: "to | yo clip -w"),
        ],
        "actions = \(cfg.actions)"
    )

    let badConfigs = [
        "",
        "BAD-NAME=1\np Plumb cat",
        "A=1\nA=2\np Plumb cat",
        "A=   \np Plumb cat",
        "palette space\np Plumb cat",
        "palette\np Plumb cat",
        "palette opt+\np Plumb cat",
        "palette opt+bogus\np Plumb cat",
        "palette opt+space extra\np Plumb cat",
        "palette opt+alt+space\np Plumb cat",
        "palette opt+space\npalette cmd+k\np Plumb cat",
        "pp Plumb cat",
        "! Plumb cat",
        "p Plumb",
        "p Plumb cat\nP Other cat",
        "p Dup cat\ne Dup cat",
    ]
    for bad in badConfigs {
        do {
            _ = try parseActionsConfig(bad)
            check(false, "expected ConfigError for: \(bad.debugDescription)")
        } catch is ConfigError {}
    }

    try withTempDir("glass-stamp") { tmpDir in
        let cfgPath = tmpDir + "/actions"
        check(fileStamp(cfgPath) == nil, "missing file stamp nil")
        try "p Plumb cat\n".write(toFile: cfgPath, atomically: true, encoding: .utf8)
        let s1 = fileStamp(cfgPath)
        check(s1 != nil, "created file has stamp")
        try "p Plumb cat\ne Explain to -e\n".write(toFile: cfgPath, atomically: true, encoding: .utf8)
        let s2 = fileStamp(cfgPath)
        check(s2 != nil && s2 != s1, "modified file changes stamp")
        check(chmod(cfgPath, 0o600) == 0, "chmod cfgPath")
        let s3 = fileStamp(cfgPath)
        check(s3 != nil && s3 != s2, "chmod changes stamp")
    }
}

private func readGen(from effects: [GlassEffect]) -> UInt64? {
    for eff in effects {
        if case .beginRead(let gen, _) = eff { return gen }
    }
    return nil
}

private func stripInfo(from effects: [GlassEffect]) -> StripInfo? {
    for eff in effects {
        if case .presentStrip(let info) = eff { return info }
    }
    return nil
}

private let testVisible = GlassRect(x: 0, y: 25, width: 1440, height: 875)
private let testAnchor = GlassPoint(x: 400, y: 500)
private let testNearAnchor = GlassPoint(x: 402, y: 502)

private func rowCenter(_ idx: Int, in frame: GlassRect) -> GlassPoint {
    let rowsTop = frame.maxY - stripBorderWidth - stripHeaderHeight
    return GlassPoint(x: frame.minX + 40, y: rowsTop - (Double(idx) + 0.5) * stripRowHeight)
}

func testResolveInputFailClosedAndFallback() {
    check(resolveInput(.abort, snarf: { "clip" }) == nil, "abort returns nil")
    check(
        resolveInput(.selection("main.go:42", cwd: "/n/box/proj"), snarf: { "clip" })
            == ResolvedInput(source: .selection("main.go:42"), cwd: "/n/box/proj"),
        "non-blank selection skips snarf"
    )
    check(
        resolveInput(.selection("   \n\t ", cwd: "/n/win/c/src"), snarf: { "snarfed-url" })
            == ResolvedInput(source: .snarf("snarfed-url"), cwd: "/n/win/c/src"),
        "blank selection falls back to snarf preserving cwd"
    )
    check(
        resolveInput(.empty(cwd: "/tmp"), snarf: { "clip" })
            == ResolvedInput(source: .snarf("clip"), cwd: "/tmp"),
        "empty AX falls back to snarf preserving cwd"
    )
    check(resolveInput(.empty(cwd: nil), snarf: { "  \n " }) == nil, "blank snarf returns nil")
}

func testMachineShortClickOpensStripAndSelects() {
    var m = GlassMachine(actionCount: 4)

    // Fast click: release before input resolves opens strip with hover 0 (never auto-dispatches).
    let rDown1 = m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 100))
    guard let g1 = readGen(from: rDown1.effects), rDown1.swallow else {
        check(false, "fast down = \(rDown1)"); return
    }
    check(m.step(.triggerUp(button: .forward, point: testNearAnchor)) == GlassStepResult(swallow: true, effects: []) && m.held == nil, "fast up while resolving clears held")
    let rIn1 = m.step(.inputFinished(gen: g1, input: ResolvedInput(source: .selection("main.go:42"), cwd: "/n/box/proj")))
    guard let info1 = stripInfo(from: rIn1.effects), rIn1.effects.count == 1 else {
        check(false, "expected single presentStrip, got \(rIn1)"); return
    }
    check(info1.input == .ready(.selection("main.go:42")) && info1.hoveredIndex == 0 && info1.cwd == "/n/box/proj", "fast click opens selection strip")
    let rSel = m.step(.stripSelectAction(index: 2))
    check(
        rSel == GlassStepResult(
            swallow: false,
            effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 100), .dispatch(actionIndex: 2, text: "main.go:42", cwd: "/n/box/proj")]
        ) && m.state == .idle,
        "stripSelectAction dispatches and restores prevPID"
    )

    // Held click: input resolves while held (hover nil), release < 6pt keeps strip open and highlights row 0.
    let g2 = readGen(from: m.step(.triggerDown(button: .right, point: testAnchor, visible: testVisible, prevPID: 101)).effects)!
    let rIn2 = m.step(.inputFinished(gen: g2, input: ResolvedInput(source: .snarf("snarfed"), cwd: "/tmp")))
    guard let info2 = stripInfo(from: rIn2.effects) else { check(false, "expected presentStrip while held"); return }
    check(info2.hoveredIndex == nil && m.held?.button == .right, "while held starts with nil hover")
    let rUp2 = m.step(.triggerUp(button: .right, point: testNearAnchor))
    guard let info2Open = stripInfo(from: rUp2.effects), rUp2.swallow else {
        check(false, "short release should keep open and highlight 0, got \(rUp2)"); return
    }
    check(info2Open.hoveredIndex == 0 && m.held == nil, "short release highlights row 0 and stays open")
    check(m.step(.stripDismiss(restoreFocus: true)) == GlassStepResult(swallow: false, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 101)]), "Esc restores prevPID")

    // Resign key does not restore focus.
    let g3 = readGen(from: m.step(.paletteHotkey(point: testAnchor, visible: testVisible, prevPID: 102)).effects)!
    _ = m.step(.inputFinished(gen: g3, input: ResolvedInput(source: .selection("x"), cwd: nil)))
    check(m.step(.stripDismiss(restoreFocus: false)) == GlassStepResult(swallow: false, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: nil)]), "resignKey restorePrevPID=nil")

    // Nil input (abort or blank) produces zero effects whether button is held or already released.
    let g4 = readGen(from: m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 103)).effects)!
    check(m.step(.inputFinished(gen: g4, input: nil)) == GlassStepResult(swallow: false, effects: []) && m.state == .idle && m.held?.button == .forward, "nil input while held stays idle, keeps held")
    check(m.step(.triggerUp(button: .forward, point: testAnchor)) == GlassStepResult(swallow: true, effects: []) && m.held == nil, "held release after nil input swallowed")

    let g5 = readGen(from: m.step(.triggerDown(button: .right, point: testAnchor, visible: testVisible, prevPID: 104)).effects)!
    _ = m.step(.triggerUp(button: .right, point: testAnchor))
    check(m.step(.inputFinished(gen: g5, input: nil)) == GlassStepResult(swallow: false, effects: []) && m.state == .idle && m.held == nil, "nil input after release stays idle")
}

func testMachineDragDispatchAndCancel() {
    var m = GlassMachine(actionCount: 4)

    let g1 = readGen(from: m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 110)).effects)!
    guard let info1 = stripInfo(from: m.step(.inputFinished(gen: g1, input: ResolvedInput(source: .selection("hello"), cwd: "/Users/me/proj"))).effects) else {
        check(false, "expected strip"); return
    }
    let row1 = rowCenter(1, in: info1.frame)
    let rDrag1 = m.step(.triggerDragged(button: .forward, point: row1, visible: testVisible))
    check(rDrag1.swallow && stripInfo(from: rDrag1.effects)?.hoveredIndex == 1, "drag highlights hovered row")
    let rBackToOrigin = m.step(.triggerDragged(button: .forward, point: testAnchor, visible: testVisible))
    check(rBackToOrigin.swallow && stripInfo(from: rBackToOrigin.effects)?.hoveredIndex == nil, "latched drag back to origin clears hover")
    _ = m.step(.triggerDragged(button: .forward, point: row1, visible: testVisible))
    let rUp1 = m.step(.triggerUp(button: .forward, point: row1))
    check(
        rUp1 == GlassStepResult(
            swallow: true,
            effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 110), .dispatch(actionIndex: 1, text: "hello", cwd: "/Users/me/proj")]
        ) && m.state == .idle && m.held == nil,
        "drag release dispatches and restores prevPID"
    )

    let g2 = readGen(from: m.step(.triggerDown(button: .right, point: testAnchor, visible: testVisible, prevPID: 111)).effects)!
    _ = m.step(.inputFinished(gen: g2, input: ResolvedInput(source: .selection("hello"), cwd: nil)))
    let outside = GlassPoint(x: 10, y: 10)
    let rCancel = m.step(.triggerUp(button: .right, point: outside))
    check(rCancel == GlassStepResult(swallow: true, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 111)]) && m.state == .idle, "drag outside cancels")
}

func testMachineConfigErrorAndToggleDismiss() {
    var m = GlassMachine(actionCount: 0, configError: "line 1: bad")

    // Trigger shows config error; drag/up over phantom row below frame does nothing; up keeps error strip open.
    let rErr = m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 120))
    guard let errInfo = stripInfo(from: rErr.effects), rErr.swallow else {
        check(false, "expected config error strip, got \(rErr)"); return
    }
    check(errInfo.input == .error("line 1: bad") && errInfo.hoveredIndex == nil, "config error strip")
    let phantomRow = GlassPoint(x: errInfo.frame.minX + 40, y: errInfo.frame.minY - 20)
    check(m.step(.triggerDragged(button: .forward, point: phantomRow, visible: testVisible)) == GlassStepResult(swallow: true, effects: []), "error drag swallowed with no hover")
    check(m.step(.triggerUp(button: .forward, point: phantomRow)) == GlassStepResult(swallow: true, effects: []) && m.held == nil, "error up swallowed and keeps strip open")
    check(m.step(.stripHover(index: 0)) == GlassStepResult(swallow: false, effects: []), "stripHover ignored on error strip")
    check(m.step(.stripSelectAction(index: 0)) == GlassStepResult(swallow: false, effects: []), "stripSelectAction ignored on error strip")

    // Triggering again toggles the persistent config error off cleanly (preserving prevPID), does not reopen.
    let rToggle = m.step(.triggerDown(button: .right, point: testAnchor, visible: testVisible, prevPID: nil))
    check(rToggle == GlassStepResult(swallow: true, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 120)]) && m.state == .idle && m.held?.button == .right, "trigger toggles persistent config error off")
    check(m.step(.triggerUp(button: .right, point: testAnchor)) == GlassStepResult(swallow: true, effects: []) && m.held == nil, "toggle release swallowed")

    // Palette hotkey also shows and toggles off persistent config error.
    let rPalErr = m.step(.paletteHotkey(point: testAnchor, visible: testVisible, prevPID: 121))
    check(!rPalErr.swallow && stripInfo(from: rPalErr.effects)?.input == .error("line 1: bad"), "palette shows persistent config error")
    check(m.step(.paletteHotkey(point: testAnchor, visible: testVisible, prevPID: nil)) == GlassStepResult(swallow: false, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 121)]) && m.state == .idle, "palette toggles config error off")

    // Fixing config clears error; setConfig while held hides strip and preserves held.
    check(m.setConfig(actionCount: 4, error: nil).isEmpty, "setConfig in idle emits no hide")
    let g = readGen(from: m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 122)).effects)!
    _ = m.step(.inputFinished(gen: g, input: ResolvedInput(source: .selection("ok"), cwd: nil)))
    let reloadEffects = m.setConfig(actionCount: 3, error: nil)
    check(reloadEffects == [.hideStrip(gen: m.currentGen, restorePrevPID: 122)] && m.state == .idle && m.held?.button == .forward, "reload while held hides strip and keeps held")
    check(m.step(.triggerUp(button: .forward, point: testAnchor)) == GlassStepResult(swallow: true, effects: []) && m.held == nil, "release after reload swallowed")

    // Async showError works in idle and is ignored while a strip is open.
    let rAsync = m.step(.showError(message: "plumb: no match", point: testAnchor, visible: testVisible, prevPID: 123))
    check(!rAsync.swallow && stripInfo(from: rAsync.effects)?.input == .error("plumb: no match"), "async showError in idle")
    check(m.step(.showError(message: "ignored", point: testAnchor, visible: testVisible, prevPID: 124)) == GlassStepResult(swallow: false, effects: []), "showError ignored while strip open")
    check(m.step(.stripDismiss(restoreFocus: true)) == GlassStepResult(swallow: false, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 123)]), "async error dismiss restores focus")
}

func testMachineStaleGenAndHideStripOrdering() {
    var m = GlassMachine(actionCount: 4)
    let g1 = readGen(from: m.step(.paletteHotkey(point: testAnchor, visible: testVisible, prevPID: 130)).effects)!
    check(m.step(.inputFinished(gen: g1 + 99, input: ResolvedInput(source: .selection("stale"), cwd: nil))) == GlassStepResult(swallow: false, effects: []), "stale gen ignored")
    _ = m.step(.inputFinished(gen: g1, input: ResolvedInput(source: .selection("first"), cwd: nil)))

    let rDismiss = m.step(.stripDismiss(restoreFocus: true))
    let hideGen = m.currentGen
    check(rDismiss == GlassStepResult(swallow: false, effects: [.hideStrip(gen: hideGen, restorePrevPID: 130)]), "dismiss emits hideStrip")
    check(
        resolveHideStrip(state: .idle, currentGen: hideGen, effectGen: hideGen, restorePrevPID: 130) == .hide(restorePrevPID: 130),
        "matching hideStrip hides and restores focus"
    )

    let g2 = readGen(from: m.step(.triggerDown(button: .right, point: testAnchor, visible: testVisible, prevPID: 131)).effects)!
    check(g2 > hideGen && m.currentGen == g2, "retrigger advances gen past hideGen")
    check(
        resolveHideStrip(state: m.state, currentGen: m.currentGen, effectGen: hideGen, restorePrevPID: 130) == .hide(restorePrevPID: nil),
        "stale hideStrip hides during resolving without restoring old PID"
    )
    _ = m.step(.triggerUp(button: .right, point: testAnchor))
    let rShow = m.step(.inputFinished(gen: g2, input: ResolvedInput(source: .selection("second"), cwd: nil)))
    check(stripInfo(from: rShow.effects)?.input == .ready(.selection("second")), "retrigger opens new strip")
    check(
        resolveHideStrip(state: m.state, currentGen: m.currentGen, effectGen: hideGen, restorePrevPID: 130) == .ignore,
        "active .strip ignores stale hideStrip"
    )
}

func testResolveDocumentWorkingDir() throws {
    let entries: [String: DocumentPathKind] = [
        "/": .searchableDir,
        "/Users/me": .searchableDir,
        "/Users/me/my proj": .searchableDir,
        "/Users/me/my proj/main.go": .file,
        "/n/box/home/me": .searchableDir,
    ]
    let probe: (String) -> DocumentPathKind? = { entries[$0] }
    let cases: [(String, String?)] = [
        ("file:///Users/me/my%20proj/main.go", "/Users/me/my proj"),
        ("file://localhost/n/box/home/me", "/n/box/home/me"),
        ("file://mac.local/n/box/home/me", "/n/box/home/me"),
        ("file://[::1]/Users/me", "/Users/me"),
        ("file://remote.example/Users/me", nil),
        ("https://example.com/Users/me", nil),
        ("file:///Users/me?q=1", nil),
        ("file://user@localhost/Users/me", nil),
        ("file:///Users/me%2Fmy%20proj/", nil),
        ("file:////Users/me/", nil),
    ]
    for (raw, want) in cases {
        let got = resolveDocumentWorkingDir(raw, localHost: "mac.local", probe: probe)
        check(got == want, "resolveDocumentWorkingDir(\(raw.debugDescription)) = \(String(describing: got)), want \(String(describing: want))")
    }

    let goldenText = try String(contentsOfFile: "../testdata/fileuri_hosts.txt", encoding: .utf8)
    var goldenCount = 0
    for (idx, lineSub) in goldenText.split(separator: "\n", omittingEmptySubsequences: false).enumerated() {
        let line = String(lineSub)
        if line.isEmpty || line.hasPrefix("#") { continue }
        let parts = line.split(separator: "\t", omittingEmptySubsequences: false).map(String.init)
        check(parts.count == 3, "golden line \(idx + 1): expected 3 fields")
        if parts.count != 3 { continue }
        let want = (parts[2] == "true")
        let got = isLocalFileHost(parts[0], localHost: parts[1])
        check(got == want, "golden line \(idx + 1): isLocalFileHost(\(parts[0].debugDescription), \(parts[1].debugDescription)) = \(got), want \(want)")
        goldenCount += 1
    }
    check(goldenCount > 0, "golden table has cases")
}

@main
struct GlassTest {
    static func main() {
        do {
            try testActionsConfigParser()
            testResolveInputFailClosedAndFallback()
            testMachineShortClickOpensStripAndSelects()
            testMachineDragDispatchAndCancel()
            testMachineConfigErrorAndToggleDismiss()
            testMachineStaleGenAndHideStripOrdering()
            try testResolveDocumentWorkingDir()
        } catch {
            fputs("FAIL uncaught error: \(error)\n", stderr)
            failures += 1
        }
        if failures > 0 {
            fputs("glass_test: \(failures) failure(s)\n", stderr)
            exit(1)
        }
        print("glass_test: PASS")
    }
}
