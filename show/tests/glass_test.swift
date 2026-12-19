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
    var snarfCalls = 0
    let snarf: (String) -> () -> String = { text in
        {
            snarfCalls += 1
            return text
        }
    }

    check(resolveInput(.abort, snarf: snarf("clip")) == nil && snarfCalls == 0, "abort returns nil without calling snarf")
    check(
        resolveInput(.selection("main.go:42", cwd: "/n/box/proj"), snarf: snarf("clip"))
            == ResolvedInput(source: .selection("main.go:42"), cwd: "/n/box/proj") && snarfCalls == 0,
        "non-blank selection skips snarf"
    )
    check(
        resolveInput(.selection("   \n\t ", cwd: "/n/win/c/src"), snarf: snarf("snarfed-url"))
            == ResolvedInput(source: .snarf("snarfed-url"), cwd: "/n/win/c/src") && snarfCalls == 1,
        "blank selection falls back to snarf preserving cwd"
    )
    check(
        resolveInput(.empty(cwd: "/tmp"), snarf: snarf("clip"))
            == ResolvedInput(source: .snarf("clip"), cwd: "/tmp") && snarfCalls == 2,
        "empty AX falls back to snarf preserving cwd"
    )
    check(resolveInput(.empty(cwd: nil), snarf: snarf("  \n ")) == nil && snarfCalls == 3, "blank snarf returns nil")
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

func testMachineDragHoldDispatchCancelAndThumbSlip() {
    var m = GlassMachine(actionCount: 4)

    // Drag onto row, back to header origin (clears stale hover), then back onto row and release to dispatch.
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

    // Drag outside frame cancels and restores prevPID.
    let g2 = readGen(from: m.step(.triggerDown(button: .right, point: testAnchor, visible: testVisible, prevPID: 111)).effects)!
    _ = m.step(.inputFinished(gen: g2, input: ResolvedInput(source: .selection("hello"), cwd: nil)))
    let outside = GlassPoint(x: 10, y: 10)
    let rCancel = m.step(.triggerUp(button: .right, point: outside))
    check(rCancel == GlassStepResult(swallow: true, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 111)]) && m.state == .idle, "drag outside cancels")

    // Thumb slip: dragging >= 6pt sideways inside header keeps strip open with row 0 highlighted.
    let g3 = readGen(from: m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 112)).effects)!
    guard let info3 = stripInfo(from: m.step(.inputFinished(gen: g3, input: ResolvedInput(source: .selection("slip"), cwd: nil))).effects) else {
        check(false, "expected strip"); return
    }
    let headerSlip = GlassPoint(x: testAnchor.x + 20, y: testAnchor.y)
    check(stripRowIndex(at: headerSlip, frame: info3.frame, actionCount: 4) == nil, "slip point is in header")
    check(m.step(.triggerDragged(button: .forward, point: headerSlip, visible: testVisible)) == GlassStepResult(swallow: true, effects: []), "slip in header keeps hover nil")
    let rSlipUp = m.step(.triggerUp(button: .forward, point: headerSlip))
    check(rSlipUp.swallow && stripInfo(from: rSlipUp.effects)?.hoveredIndex == 0 && m.held == nil, "thumb slip in header stays open")
    _ = m.step(.stripDismiss(restoreFocus: true))

    // Movement before strip appears updates origin, anchor, and display visible rect; does not count as drag.
    let secondVisible = GlassRect(x: 1440, y: 25, width: 1440, height: 875)
    let g4 = readGen(from: m.step(.triggerDown(button: .forward, point: testAnchor, visible: testVisible, prevPID: 113)).effects)!
    let movedToSecond = GlassPoint(x: 1600, y: 500)
    check(m.step(.triggerDragged(button: .forward, point: movedToSecond, visible: secondVisible)) == GlassStepResult(swallow: true, effects: []), "drag while resolving swallowed")
    guard let info4 = stripInfo(from: m.step(.inputFinished(gen: g4, input: ResolvedInput(source: .selection("drift"), cwd: nil))).effects) else {
        check(false, "expected strip after resolve drift"); return
    }
    check(info4.frame.minX >= secondVisible.minX && info4.frame.maxX <= secondVisible.maxX, "strip follows cursor onto second display")
    let smallAfterShow = GlassPoint(x: movedToSecond.x + 2, y: movedToSecond.y - 2)
    check(stripRowIndex(at: smallAfterShow, frame: info4.frame, actionCount: 4) == nil, "anchor followed live cursor")
    let rDriftUp = m.step(.triggerUp(button: .forward, point: smallAfterShow))
    check(rDriftUp.swallow && stripInfo(from: rDriftUp.effects)?.hoveredIndex == 0, "pre-show movement does not dispatch or cancel")
    _ = m.step(.stripDismiss(restoreFocus: true))

    // Bottom-edge clamping puts a row directly under downPoint; release < 6pt must stay open, not dispatch.
    let bottomPt = GlassPoint(x: 400, y: 45)
    let g5 = readGen(from: m.step(.triggerDown(button: .forward, point: bottomPt, visible: testVisible, prevPID: 114)).effects)!
    guard let info5 = stripInfo(from: m.step(.inputFinished(gen: g5, input: ResolvedInput(source: .selection("edge"), cwd: nil))).effects) else {
        check(false, "expected bottom-clamped strip"); return
    }
    guard let clampedRow = stripRowIndex(at: bottomPt, frame: info5.frame, actionCount: 4) else {
        check(false, "bottom clamping places a row under downPoint"); return
    }
    let jitter = GlassPoint(x: bottomPt.x + 2, y: bottomPt.y + 2)
    check(m.step(.triggerDragged(button: .forward, point: jitter, visible: testVisible)) == GlassStepResult(swallow: true, effects: []), "jitter below threshold does not highlight clamped row")
    let rBottomUp = m.step(.triggerUp(button: .forward, point: jitter))
    check(rBottomUp.swallow && stripInfo(from: rBottomUp.effects)?.hoveredIndex == 0, "bottom-edge short click stays open instead of dispatching")
    if case .strip = m.state {} else { check(false, "expected strip to remain open at bottom edge") }
    _ = m.step(.stripDismiss(restoreFocus: true))

    // Bottom-edge clamped drag out >= 6pt onto another row and back to downPoint must dispatch the highlighted row.
    let g6 = readGen(from: m.step(.triggerDown(button: .forward, point: bottomPt, visible: testVisible, prevPID: 115)).effects)!
    guard let info6 = stripInfo(from: m.step(.inputFinished(gen: g6, input: ResolvedInput(source: .selection("edge-drag"), cwd: nil))).effects) else {
        check(false, "expected bottom-clamped strip for drag"); return
    }
    let otherRow = (clampedRow == 0) ? 1 : 0
    _ = m.step(.triggerDragged(button: .forward, point: rowCenter(otherRow, in: info6.frame), visible: testVisible))
    let rReturn = m.step(.triggerDragged(button: .forward, point: bottomPt, visible: testVisible))
    check(rReturn.swallow && stripInfo(from: rReturn.effects)?.hoveredIndex == clampedRow, "latched drag back to bottomPt highlights clamped row")
    let rDispatchClamped = m.step(.triggerUp(button: .forward, point: bottomPt))
    check(
        rDispatchClamped == GlassStepResult(
            swallow: true,
            effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 115), .dispatch(actionIndex: clampedRow, text: "edge-drag", cwd: nil)]
        ) && m.state == .idle,
        "latched bottom-edge drag back to press point dispatches highlighted row"
    )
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

func testMachineCrossButtonIsolation() {
    let pairs: [(TriggerButton, TriggerButton)] = [(.forward, .right), (.right, .forward)]
    for (active, other) in pairs {
        var m = GlassMachine(actionCount: 4)

        func assertOtherIgnored(_ label: String) {
            let savedState = m.state
            let savedHeld = m.held
            check(m.step(.triggerDown(button: other, point: testAnchor, visible: testVisible, prevPID: 299)) == GlassStepResult(swallow: false, effects: []), "\(label): other down")
            check(m.step(.triggerDragged(button: other, point: testNearAnchor, visible: testVisible)) == GlassStepResult(swallow: false, effects: []), "\(label): other drag")
            check(m.step(.triggerUp(button: other, point: testAnchor)) == GlassStepResult(swallow: false, effects: []), "\(label): other up")
            check(m.step(.paletteHotkey(point: testAnchor, visible: testVisible, prevPID: 299)) == GlassStepResult(swallow: false, effects: []), "\(label): palette ignored while held")
            check(m.step(.showError(message: "err", point: testAnchor, visible: testVisible, prevPID: 299)) == GlassStepResult(swallow: false, effects: []), "\(label): showError ignored while held")
            check(m.state == savedState && m.held == savedHeld, "\(label): state and held unchanged")
        }

        // Resolving
        let g1 = readGen(from: m.step(.triggerDown(button: active, point: testAnchor, visible: testVisible, prevPID: 200)).effects)!
        assertOtherIgnored("\(active) resolving")

        // Ready strip while held
        _ = m.step(.inputFinished(gen: g1, input: ResolvedInput(source: .selection("sel"), cwd: nil)))
        assertOtherIgnored("\(active) strip ready")

        // Dismiss via Esc while held -> idle with held still set
        _ = m.step(.stripDismiss(restoreFocus: true))
        assertOtherIgnored("\(active) post-dismiss idle")
        check(m.step(.triggerUp(button: active, point: testAnchor)) == GlassStepResult(swallow: true, effects: []) && m.held == nil, "\(active) up clears held")

        // Config error strip while held
        _ = m.setConfig(actionCount: 0, error: "bad")
        _ = m.step(.triggerDown(button: active, point: testAnchor, visible: testVisible, prevPID: 201))
        assertOtherIgnored("\(active) strip error")
        // cancelAll clears held and hides strip
        let rCancelAll = m.step(.cancelAll)
        check(rCancelAll == GlassStepResult(swallow: false, effects: [.hideStrip(gen: m.currentGen, restorePrevPID: 201)]) && m.state == .idle && m.held == nil, "\(active) cancelAll hides and clears held")
    }
}

func testStripGeometryAndPreview() {
    let vis = GlassRect(x: 0, y: 25, width: 1440, height: 875)
    let f = computeStripFrame(anchor: GlassPoint(x: 500, y: 600), actionCount: 4, visible: vis)
    check(f.minX >= vis.minX && f.maxX <= vis.maxX && f.minY >= vis.minY && f.maxY <= vis.maxY, "frame in visible")
    let fEdge = computeStripFrame(anchor: GlassPoint(x: 1435, y: 30), actionCount: 4, visible: vis)
    check(fEdge.minX >= vis.minX && fEdge.maxX <= vis.maxX && fEdge.minY >= vis.minY && fEdge.maxY <= vis.maxY, "edge frame clamped")

    let rowsTop = f.maxY - stripBorderWidth - stripHeaderHeight
    check(stripRowIndex(at: GlassPoint(x: f.minX + 20, y: f.maxY - 1.0), frame: f, actionCount: 4) == nil, "top border")
    check(stripRowIndex(at: GlassPoint(x: f.minX + 20, y: f.maxY - stripBorderWidth - stripHeaderHeight / 2.0), frame: f, actionCount: 4) == nil, "header")
    for i in 0..<4 {
        let midY = rowsTop - (Double(i) + 0.5) * stripRowHeight
        check(stripRowIndex(at: GlassPoint(x: f.minX + 20, y: midY), frame: f, actionCount: 4) == i, "row \(i)")
    }
    check(stripRowIndex(at: GlassPoint(x: f.minX - 1, y: rowsTop - 10), frame: f, actionCount: 4) == nil, "outside X")

    check(formatSourcePreview(.ready(.selection("  hello\n\tworld  "))) == "sel: hello world", "sel preview")
    check(formatSourcePreview(.error("line 1: bad")) == "err: line 1: bad", "error preview")
    check(formatSourcePreview(.ready(.snarf(String(repeating: "a", count: 50))), maxScalars: 10) == "snarf: aaaaaaaaaa...", "truncated preview")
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
        ("file:///Users/me/", "/Users/me"),
        ("file:///Users/me/my%20proj/", "/Users/me/my proj"),
        ("file:///Users/me/my%20proj/main.go", "/Users/me/my proj"),
        ("file://localhost/n/box/home/me", "/n/box/home/me"),
        ("file://mac.local/n/box/home/me", "/n/box/home/me"),
        ("file://mac/Users/me", "/Users/me"),
        ("file://127.0.0.1/Users/me", "/Users/me"),
        ("file://127.0.1.1/Users/me", "/Users/me"),
        ("file://[::1]/Users/me", "/Users/me"),
        ("file:///", "/"),
        ("file://remote.example/Users/me", nil),
        ("https://example.com/Users/me", nil),
        ("file:///var/root/", nil),
        ("file:///Users/me/missing", nil),
        ("file:///Users/me?q=1", nil),
        ("file:///Users/me#frag", nil),
        ("file://user@localhost/Users/me", nil),
        ("file://localhost:80/Users/me", nil),
        ("file:///Users/me%2Fmy%20proj/", nil),
        ("file:////Users/me/", nil),
        ("", nil),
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

    for ch in "abcdefghijklmnopqrstuvwxyz0123456789" {
        check(mnemonicKeyCode(ch) != nil, "mnemonicKeyCode(\(ch)) should map to a Carbon keyCode")
    }
}

func testIsLocalFileHostIPv6Matching() {
    let cases: [(String, String, Bool)] = [
        ("2001:0db8::1", "2001:db8::1", true),
        ("[2001:0db8::1]", "2001:db8::1", true),
        ("2001:db8:0:0::1", "[2001:0DB8::1]", true),
        ("2001:db8::2", "2001:db8::1", false),
        ("0:0:0:0:0:0:0:1", "mac", true),
        ("::ffff:10.0.0.1", "::ffff:10.0.0.1", false),
        ("10.0.0.1", "::ffff:10.0.0.1", false),
        ("2001:db8::1", "2001:db8::1%en0", false),
        ("2001:db8::1%en0", "2001:db8::1", false),
        ("mac", "2001:db8::1", false),
    ]
    for (rawHost, localHost, want) in cases {
        let got = isLocalFileHost(rawHost, localHost: localHost)
        check(got == want, "isLocalFileHost(\(rawHost.debugDescription), \(localHost.debugDescription)) = \(got), want \(want)")
    }

    let probe: (String) -> DocumentPathKind? = { $0 == "/Users/me" ? .searchableDir : nil }
    check(
        resolveDocumentWorkingDir("file://[2001:0db8::1]/Users/me", localHost: "2001:db8::1", probe: probe) == "/Users/me",
        "IPv6 file URI canonical match"
    )
    check(
        resolveDocumentWorkingDir("file://[2001:0db8::2]/Users/me", localHost: "2001:db8::1", probe: probe) == nil,
        "IPv6 file URI mismatch"
    )
}

@main
struct GlassTest {
    static func main() {
        do {
            try testActionsConfigParser()
            testResolveInputFailClosedAndFallback()
            testMachineShortClickOpensStripAndSelects()
            testMachineDragHoldDispatchCancelAndThumbSlip()
            testMachineConfigErrorAndToggleDismiss()
            testMachineStaleGenAndHideStripOrdering()
            testMachineCrossButtonIsolation()
            testStripGeometryAndPreview()
            try testResolveDocumentWorkingDir()
            testIsLocalFileHostIPv6Matching()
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
