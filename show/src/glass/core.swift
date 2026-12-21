import Darwin
import Foundation

struct GlassPoint: Equatable {
    let x: Double
    let y: Double
}

struct GlassRect: Equatable {
    let x: Double
    let y: Double
    let width: Double
    let height: Double

    var minX: Double { x }
    var minY: Double { y }
    var maxX: Double { x + width }
    var maxY: Double { y + height }
}

enum InputSource: Equatable {
    case selection(String)
    case snarf(String)

    var text: String {
        switch self {
        case .selection(let s), .snarf(let s):
            return s
        }
    }
}

enum AXReadResult: Equatable {
    case selection(String, cwd: String?)
    case empty(cwd: String?)
    case abort
}

enum TriggerButton: Equatable {
    case right
    case forward
}

enum HoldPhase: Equatable {
    case pressed(GlassPoint)
    case dragging
}

struct Held: Equatable {
    let button: TriggerButton
    var phase: HoldPhase
}

struct ResolvedInput: Equatable {
    let source: InputSource
    let cwd: String?
}

func resolveInput(_ ax: AXReadResult, snarf: () -> String) -> ResolvedInput? {
    switch ax {
    case .abort:
        return nil
    case .selection(let s, let cwd):
        if !isBlankString(s) {
            return ResolvedInput(source: .selection(s), cwd: cwd)
        }
        let clip = snarf()
        return isBlankString(clip) ? nil : ResolvedInput(source: .snarf(clip), cwd: cwd)
    case .empty(let cwd):
        let clip = snarf()
        return isBlankString(clip) ? nil : ResolvedInput(source: .snarf(clip), cwd: cwd)
    }
}

enum StripInput: Equatable {
    case ready(InputSource)
    case error(String)
}

struct ResolveInfo: Equatable {
    let gen: UInt64
    var point: GlassPoint
    var visible: GlassRect
    let prevPID: Int32?
}

struct StripInfo: Equatable {
    let gen: UInt64
    let frame: GlassRect
    let prevPID: Int32?
    let input: StripInput
    var hoveredIndex: Int?
    let cwd: String?
}

enum GlassState: Equatable {
    case idle
    case resolving(ResolveInfo)
    case strip(StripInfo)
}

enum GlassEvent: Equatable {
    case triggerDown(button: TriggerButton, point: GlassPoint, visible: GlassRect, prevPID: Int32?)
    case triggerDragged(button: TriggerButton, point: GlassPoint, visible: GlassRect)
    case triggerUp(button: TriggerButton, point: GlassPoint)
    case inputFinished(gen: UInt64, input: ResolvedInput?)
    case paletteHotkey(point: GlassPoint, visible: GlassRect, prevPID: Int32?)
    case showError(message: String, point: GlassPoint, visible: GlassRect, prevPID: Int32?)
    case stripHover(index: Int?)
    case stripSelectAction(index: Int)
    case stripDismiss(restoreFocus: Bool)
    case cancelAll
}

enum GlassEffect: Equatable {
    case beginRead(gen: UInt64, prevPID: Int32?)
    case presentStrip(StripInfo)
    case hideStrip(gen: UInt64, restorePrevPID: Int32?)
    case dispatch(actionIndex: Int, text: String, cwd: String?)
}

enum DocumentPathKind {
    case searchableDir
    case file
}

private func stripIPv6Brackets(_ s: String) -> String {
    if s.hasPrefix("["), s.hasSuffix("]"), s.count >= 2 {
        return String(s.dropFirst().dropLast())
    }
    return s
}

private enum ParsedIP: Equatable {
    case v4(UInt32)
    case v6([UInt8])
    case rejected

    var isLoopback: Bool {
        switch self {
        case .v4(let addr):
            return (addr >> 24) == 127
        case .v6(let bytes):
            return bytes[0..<15].allSatisfy { $0 == 0 } && bytes[15] == 1
        case .rejected:
            return false
        }
    }
}

private func parseIP(_ s: String) -> ParsedIP? {
    let bare = stripIPv6Brackets(s)
    if bare.contains("%") {
        let noZone = String(bare.prefix { $0 != "%" })
        var v6 = in6_addr()
        return inet_pton(AF_INET6, noZone, &v6) == 1 ? .rejected : nil
    }
    var v4 = in_addr()
    if inet_pton(AF_INET, bare, &v4) == 1 {
        return .v4(UInt32(bigEndian: v4.s_addr))
    }
    var v6 = in6_addr()
    if inet_pton(AF_INET6, bare, &v6) == 1 {
        let bytes = withUnsafeBytes(of: &v6) { Array($0) }
        guard bytes.count == 16 else { return nil }
        let is4In6 = bytes[0..<10].allSatisfy { $0 == 0 } && bytes[10] == 0xff && bytes[11] == 0xff
        if is4In6 {
            return .rejected
        }
        return .v6(bytes)
    }
    return nil
}

func isLocalFileHost(_ rawHost: String?, localHost: String) -> Bool {
    guard let raw = rawHost, !raw.isEmpty else { return true }
    let h = raw.hasSuffix(".") ? String(raw.dropLast()) : raw
    if h.isEmpty || h.contains("%") { return false }
    if h.caseInsensitiveCompare("localhost") == .orderedSame {
        return true
    }
    let lhRaw = localHost.trimmingCharacters(in: .whitespacesAndNewlines)
    let lh = lhRaw.hasSuffix(".") ? String(lhRaw.dropLast()) : lhRaw
    if let ip = parseIP(h) {
        if ip == .rejected { return false }
        if ip.isLoopback { return true }
        guard !lh.isEmpty, let localIP = parseIP(lh), localIP != .rejected else { return false }
        return ip == localIP
    }
    guard !lh.isEmpty, parseIP(lh) == nil else { return false }
    if h.caseInsensitiveCompare(lh) == .orderedSame {
        return true
    }
    if !lh.contains(".") {
        return h.caseInsensitiveCompare(lh + ".local") == .orderedSame
    }
    let short = lh.split(separator: ".", maxSplits: 1).first.map(String.init) ?? ""
    return !short.isEmpty && h.caseInsensitiveCompare(short) == .orderedSame
}

func resolveDocumentWorkingDir(_ raw: String, localHost: String = "", probe: (String) -> DocumentPathKind?) -> String? {
    guard !raw.isEmpty, !raw.contains("?"), !raw.contains("#"),
          let comps = URLComponents(string: raw),
          let url = comps.url, url.isFileURL,
          url.user == nil, url.port == nil,
          isLocalFileHost(url.host, localHost: localHost)
    else {
        return nil
    }
    let encPath = comps.percentEncodedPath
    guard encPath.hasPrefix("/"), !encPath.hasPrefix("//"), !encPath.lowercased().contains("%2f") else {
        return nil
    }
    let path = url.path
    guard path.hasPrefix("/"), !path.hasPrefix("//"), !path.contains("\0"), let kind = probe(path) else {
        return nil
    }
    switch kind {
    case .searchableDir:
        return path
    case .file:
        return (path as NSString).deletingLastPathComponent
    }
}

struct GlassStepResult: Equatable {
    let swallow: Bool
    let effects: [GlassEffect]
}

let glassDragThreshold: Double = 6.0
let stripWidth: Double = 400.0
let stripBorderWidth: Double = 2.0
let stripHeaderHeight: Double = 38.0
let stripRowHeight: Double = 44.0
private let stripScreenMargin: Double = 6.0

private func clampGlass(_ v: Double, _ lo: Double, _ hi: Double) -> Double {
    min(max(v, lo), hi)
}

func computeStripHeight(actionCount: Int) -> Double {
    2.0 * stripBorderWidth + stripHeaderHeight + Double(max(0, actionCount)) * stripRowHeight
}

func computeStripFrame(
    anchor: GlassPoint,
    actionCount: Int,
    visible: GlassRect
) -> GlassRect {
    let w = min(stripWidth, max(200.0, visible.width - 2.0 * stripScreenMargin))
    let h = computeStripHeight(actionCount: actionCount)
    let loX = visible.minX + stripScreenMargin
    let hiX = max(loX, visible.maxX - w - stripScreenMargin)
    let loY = visible.minY + stripScreenMargin
    let hiY = max(loY, visible.maxY - h - stripScreenMargin)

    let rawX = anchor.x - w / 2.0
    let rawTopY = anchor.y + stripBorderWidth + stripHeaderHeight / 2.0

    let x = clampGlass(rawX, loX, hiX).rounded(.down)
    let y = clampGlass(rawTopY - h, loY, hiY).rounded(.down)
    return GlassRect(x: x, y: y, width: w.rounded(.down), height: h.rounded(.down))
}

private func pointInRect(_ point: GlassPoint, _ rect: GlassRect) -> Bool {
    point.x >= rect.minX && point.x <= rect.maxX && point.y >= rect.minY && point.y <= rect.maxY
}

func stripRowIndex(
    at point: GlassPoint,
    frame: GlassRect,
    actionCount: Int
) -> Int? {
    guard actionCount > 0 else { return nil }
    guard point.x >= frame.minX && point.x <= frame.maxX else { return nil }
    let rowsTopY = frame.maxY - stripBorderWidth - stripHeaderHeight
    let rowsBottomY = rowsTopY - Double(actionCount) * stripRowHeight
    guard point.y <= rowsTopY && point.y > rowsBottomY else { return nil }
    let idx = Int((rowsTopY - point.y) / stripRowHeight)
    return (idx >= 0 && idx < actionCount) ? idx : nil
}

func formatSourcePreview(_ input: StripInput, maxScalars: Int = 64) -> String {
    switch input {
    case .ready(.selection(let text)):
        return "sel: \(compactPreviewText(text, maxScalars: maxScalars))"
    case .ready(.snarf(let text)):
        return "snarf: \(compactPreviewText(text, maxScalars: maxScalars))"
    case .error(let msg):
        return "err: \(compactPreviewText(msg, maxScalars: maxScalars))"
    }
}

private func compactPreviewText(_ raw: String, maxScalars: Int) -> String {
    var out = ""
    out.reserveCapacity(min(raw.utf8.count, maxScalars + 3))
    var count = 0
    var inSpace = true
    var truncated = false

    for s in raw.unicodeScalars {
        if s.properties.isWhitespace {
            if !inSpace {
                if count >= maxScalars { truncated = true; break }
                out.append(" ")
                count += 1
                inSpace = true
            }
            continue
        }
        if count >= maxScalars { truncated = true; break }
        out.unicodeScalars.append(s)
        count += 1
        inSpace = false
    }
    while out.last == " " { out.removeLast() }
    if truncated && !out.isEmpty { out.append("...") }
    return out
}

struct GlassMachine {
    private(set) var state: GlassState = .idle
    private(set) var held: Held? = nil
    private(set) var actionCount: Int
    private(set) var configError: String?
    private var nextGen: UInt64 = 0

    var currentGen: UInt64 { nextGen }

    init(actionCount: Int, configError: String? = nil) {
        self.actionCount = max(0, actionCount)
        self.configError = configError
    }

    mutating func setConfig(actionCount: Int, error: String?) -> [GlassEffect] {
        self.actionCount = max(0, actionCount)
        self.configError = error
        let gen = bumpGen()
        if case .strip(let s) = state {
            state = .idle
            return [.hideStrip(gen: gen, restorePrevPID: s.prevPID)]
        }
        state = .idle
        return []
    }

    private mutating func bumpGen() -> UInt64 {
        nextGen &+= 1
        if nextGen == 0 { nextGen = 1 }
        return nextGen
    }

    private var activePrevPID: Int32? {
        switch state {
        case .idle: return nil
        case .resolving(let r): return r.prevPID
        case .strip(let s): return s.prevPID
        }
    }

    private func distanceSquared(_ a: GlassPoint, _ b: GlassPoint) -> Double {
        let dx = a.x - b.x
        let dy = a.y - b.y
        return dx * dx + dy * dy
    }

    private func makeErrorStrip(
        gen: UInt64,
        message: String,
        point: GlassPoint,
        visible: GlassRect,
        prevPID: Int32?
    ) -> StripInfo {
        StripInfo(
            gen: gen,
            frame: computeStripFrame(anchor: point, actionCount: 0, visible: visible),
            prevPID: prevPID,
            input: .error(message),
            hoveredIndex: nil,
            cwd: nil
        )
    }

    private mutating func beginTrigger(
        button: TriggerButton?,
        point: GlassPoint,
        visible: GlassRect,
        prevPID: Int32?
    ) -> GlassStepResult {
        if let h = held {
            return GlassStepResult(swallow: button == h.button, effects: [])
        }
        if case .strip(let s) = state {
            let gen = bumpGen()
            if let b = button { held = Held(button: b, phase: .pressed(point)) }
            state = .idle
            return GlassStepResult(swallow: button != nil, effects: [.hideStrip(gen: gen, restorePrevPID: s.prevPID)])
        }
        if let err = configError {
            let effPrev = prevPID ?? activePrevPID
            let gen = bumpGen()
            if let b = button { held = Held(button: b, phase: .pressed(point)) }
            let info = makeErrorStrip(gen: gen, message: err, point: point, visible: visible, prevPID: effPrev)
            state = .strip(info)
            return GlassStepResult(swallow: button != nil, effects: [.presentStrip(info)])
        }
        guard actionCount > 0 else {
            return GlassStepResult(swallow: false, effects: [])
        }
        let effPrev = prevPID ?? activePrevPID
        let gen = bumpGen()
        if let b = button { held = Held(button: b, phase: .pressed(point)) }
        state = .resolving(ResolveInfo(gen: gen, point: point, visible: visible, prevPID: effPrev))
        return GlassStepResult(swallow: button != nil, effects: [.beginRead(gen: gen, prevPID: effPrev)])
    }

    mutating func step(_ event: GlassEvent) -> GlassStepResult {
        switch event {
        case .triggerDown(let button, let point, let visible, let prevPID):
            return beginTrigger(button: button, point: point, visible: visible, prevPID: prevPID)

        case .paletteHotkey(let point, let visible, let prevPID):
            return beginTrigger(button: nil, point: point, visible: visible, prevPID: prevPID)

        case .triggerDragged(let button, let point, let visible):
            guard var h = held, h.button == button else {
                return GlassStepResult(swallow: false, effects: [])
            }
            switch state {
            case .resolving(var r):
                h.phase = .pressed(point)
                held = h
                r.point = point
                r.visible = visible
                state = .resolving(r)
                return GlassStepResult(swallow: true, effects: [])

            case .strip(var s):
                guard case .ready = s.input else {
                    return GlassStepResult(swallow: true, effects: [])
                }
                if case .pressed(let origin) = h.phase {
                    if distanceSquared(point, origin) < glassDragThreshold * glassDragThreshold {
                        return GlassStepResult(swallow: true, effects: [])
                    }
                    h.phase = .dragging
                    held = h
                }
                let hovered = stripRowIndex(at: point, frame: s.frame, actionCount: actionCount)
                if s.hoveredIndex != hovered {
                    s.hoveredIndex = hovered
                    state = .strip(s)
                    return GlassStepResult(swallow: true, effects: [.presentStrip(s)])
                }
                return GlassStepResult(swallow: true, effects: [])

            case .idle:
                return GlassStepResult(swallow: true, effects: [])
            }

        case .triggerUp(let button, let point):
            guard let h = held, h.button == button else {
                return GlassStepResult(swallow: false, effects: [])
            }
            held = nil
            guard case .strip(var s) = state, case .ready(let source) = s.input else {
                return GlassStepResult(swallow: true, effects: [])
            }
            let dragged: Bool
            switch h.phase {
            case .dragging:
                dragged = true
            case .pressed(let origin):
                dragged = distanceSquared(point, origin) >= glassDragThreshold * glassDragThreshold
            }
            if dragged, let idx = stripRowIndex(at: point, frame: s.frame, actionCount: actionCount) {
                let gen = bumpGen()
                state = .idle
                return GlassStepResult(
                    swallow: true,
                    effects: [
                        .hideStrip(gen: gen, restorePrevPID: s.prevPID),
                        .dispatch(actionIndex: idx, text: source.text, cwd: s.cwd),
                    ]
                )
            }
            if dragged && !pointInRect(point, s.frame) {
                let gen = bumpGen()
                state = .idle
                return GlassStepResult(swallow: true, effects: [.hideStrip(gen: gen, restorePrevPID: s.prevPID)])
            }
            if s.hoveredIndex == nil && actionCount > 0 {
                s.hoveredIndex = 0
                state = .strip(s)
                return GlassStepResult(swallow: true, effects: [.presentStrip(s)])
            }
            return GlassStepResult(swallow: true, effects: [])

        case .inputFinished(let gen, let input):
            guard case .resolving(let r) = state, r.gen == gen else {
                return GlassStepResult(swallow: false, effects: [])
            }
            guard let resolved = input, actionCount > 0 else {
                state = .idle
                return GlassStepResult(swallow: false, effects: [])
            }
            let frame = computeStripFrame(anchor: r.point, actionCount: actionCount, visible: r.visible)
            let info = StripInfo(
                gen: r.gen,
                frame: frame,
                prevPID: r.prevPID,
                input: .ready(resolved.source),
                hoveredIndex: (held == nil) ? 0 : nil,
                cwd: resolved.cwd
            )
            state = .strip(info)
            return GlassStepResult(swallow: false, effects: [.presentStrip(info)])

        case .showError(let message, let point, let visible, let prevPID):
            guard held == nil, case .idle = state else {
                return GlassStepResult(swallow: false, effects: [])
            }
            let gen = bumpGen()
            let info = makeErrorStrip(gen: gen, message: message, point: point, visible: visible, prevPID: prevPID)
            state = .strip(info)
            return GlassStepResult(swallow: false, effects: [.presentStrip(info)])

        case .stripHover(let index):
            guard held == nil, case .strip(var s) = state, case .ready = s.input else {
                return GlassStepResult(swallow: false, effects: [])
            }
            let clamped = index.flatMap { ($0 >= 0 && $0 < actionCount) ? $0 : nil }
            if s.hoveredIndex != clamped {
                s.hoveredIndex = clamped
                state = .strip(s)
                return GlassStepResult(swallow: false, effects: [.presentStrip(s)])
            }
            return GlassStepResult(swallow: false, effects: [])

        case .stripSelectAction(let index):
            guard case .strip(let s) = state, case .ready(let source) = s.input, index >= 0, index < actionCount else {
                return GlassStepResult(swallow: false, effects: [])
            }
            let gen = bumpGen()
            state = .idle
            return GlassStepResult(
                swallow: false,
                effects: [
                    .hideStrip(gen: gen, restorePrevPID: s.prevPID),
                    .dispatch(actionIndex: index, text: source.text, cwd: s.cwd),
                ]
            )

        case .stripDismiss(let restoreFocus):
            guard case .strip(let s) = state else {
                return GlassStepResult(swallow: false, effects: [])
            }
            let gen = bumpGen()
            state = .idle
            return GlassStepResult(
                swallow: false,
                effects: [.hideStrip(gen: gen, restorePrevPID: restoreFocus ? s.prevPID : nil)]
            )

        case .cancelAll:
            let gen = bumpGen()
            held = nil
            if case .strip(let s) = state {
                state = .idle
                return GlassStepResult(swallow: false, effects: [.hideStrip(gen: gen, restorePrevPID: s.prevPID)])
            }
            state = .idle
            return GlassStepResult(swallow: false, effects: [])
        }
    }
}

enum HideStripAction: Equatable {
    case ignore
    case hide(restorePrevPID: Int32?)
}

func resolveHideStrip(
    state: GlassState,
    currentGen: UInt64,
    effectGen: UInt64,
    restorePrevPID: Int32?
) -> HideStripAction {
    if case .strip = state { return .ignore }
    return .hide(restorePrevPID: effectGen == currentGen ? restorePrevPID : nil)
}
