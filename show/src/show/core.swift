let showUsageText = """
usage: show [-q] [-t title] [-w dir] [-l addr] [--] [cmd [arg...]]
  display command output or piped stdin in a floating panel
  -q         wait for output or non-zero exit before showing
  -t title   window title override
  -w dir     working directory
  -l addr    select line or range at EOF (L[:C][,M[:D]])

flags must precede command (use -- before a command starting with -); reads stdin when no command (or -) is given.
right-click sends selection or word on stdin to $SHOW_CLICK (default: plumb, empty disables).
"""

struct UsageError: Error, CustomStringConvertible, Equatable {
    let message: String
    var description: String { message }
}

struct LineRange: Equatable {
    let start: Int
    let end: Int
}

struct ShowOpts: Equatable {
    let quiet: Bool
    let title: String
    let clickCmd: String?
    let wdir: String?
    let line: LineRange?
    let argv: [String]
}

enum ShowAction: Equatable {
    case run(ShowOpts)
    case help
}

private func cleanTitle(_ raw: String) -> String {
    var out = ""
    out.reserveCapacity(min(raw.utf8.count, 128))
    var count = 0
    for s in raw.unicodeScalars {
        if count == 120 {
            out.append("...")
            break
        }
        if s == "\n" || s == "\r" || s == "\t" {
            out.append(" ")
        } else {
            out.unicodeScalars.append(s)
        }
        count += 1
    }
    return out
}

private func parsePosInt(_ s: Substring) -> Int? {
    guard let first = s.unicodeScalars.first, first >= "1" && first <= "9",
          s.unicodeScalars.allSatisfy({ $0 >= "0" && $0 <= "9" }),
          let n = Int(s)
    else {
        return nil
    }
    return n
}

private func parseEndpoint(_ s: Substring) -> (line: Int, col: Int?)? {
    if let colon = s.firstIndex(of: ":") {
        let lhs = s[..<colon]
        let rhs = s[s.index(after: colon)...]
        guard let line = parsePosInt(lhs), let col = parsePosInt(rhs) else { return nil }
        return (line, col)
    }
    guard let line = parsePosInt(s) else { return nil }
    return (line, nil)
}

private func parseLineRange(_ raw: String) throws -> LineRange {
    let err = UsageError(message: "-l requires L[:C][,M[:D]] with positive integers")
    let s = raw[...]
    guard let sep = s.firstIndex(of: ",") else {
        guard let ep = parseEndpoint(s) else { throw err }
        return LineRange(start: ep.line, end: ep.line)
    }
    guard let a = parseEndpoint(s[..<sep]), let b = parseEndpoint(s[s.index(after: sep)...]) else {
        throw err
    }
    if b.line < a.line { throw err }
    if b.line == a.line, let aCol = a.col, let bCol = b.col, bCol < aCol { throw err }
    return LineRange(start: a.line, end: b.line)
}

func expandTilde(_ path: String, home: String) -> String {
    guard !home.isEmpty else { return path }
    if path == "~" { return home }
    if path.hasPrefix("~/") { return home + String(path.dropFirst()) }
    return path
}

func parseShowArgs(_ args: [String], envClick: String?, stdinTTY: Bool) throws -> ShowAction {
    var quiet = false
    var titleOverride: String?
    var wdirOverride: String?
    var lineOverride: LineRange?
    var argv: [String] = []
    var afterDash = false

    var i = 0
    while i < args.count {
        let a = args[i]
        if a == "--" {
            argv = Array(args[(i + 1)...])
            afterDash = true
            break
        }
        if a == "-" || !a.hasPrefix("-") {
            argv = Array(args[i...])
            break
        }

        let name: String
        let hasVal: Bool
        var val: String
        if let eq = a.firstIndex(of: "=") {
            name = String(a[..<eq])
            val = String(a[a.index(after: eq)...])
            hasVal = true
        } else {
            name = a
            val = ""
            hasVal = false
        }

        switch name {
        case "-h", "-help", "--help":
            if hasVal {
                throw UsageError(message: "flag does not take a value: \(name)")
            }
            return .help
        case "-q":
            if hasVal {
                throw UsageError(message: "flag does not take a value: -q")
            }
            quiet = true
        case "-t", "-w", "-l":
            if !hasVal {
                i += 1
                if i >= args.count {
                    throw UsageError(message: "flag needs an argument: \(name)")
                }
                val = args[i]
            }
            if isBlankString(val) {
                throw UsageError(message: "\(name) requires a non-empty value")
            }
            switch name {
            case "-t": titleOverride = val
            case "-w": wdirOverride = val
            case "-l": lineOverride = try parseLineRange(val)
            default: preconditionFailure("unhandled value flag \(name)")
            }
        default:
            throw UsageError(message: "unknown flag: \(name)")
        }
        i += 1
    }

    let explicitStdin = (!afterDash && argv == ["-"])
    if explicitStdin {
        argv = []
    }
    if argv.isEmpty && !explicitStdin && stdinTTY {
        throw UsageError(message: "missing command or piped stdin (see -h for usage)")
    }

    let click: String?
    if let raw = envClick {
        let trimmed = String(trimSpaceTab(raw[...]))
        click = trimmed.isEmpty ? nil : trimmed
    } else {
        click = "plumb"
    }

    let rawTitle = titleOverride ?? (argv.isEmpty ? "show" : argv.joined(separator: " "))
    return .run(ShowOpts(
        quiet: quiet,
        title: cleanTitle(rawTitle),
        clickCmd: click,
        wdir: wdirOverride,
        line: lineOverride,
        argv: argv
    ))
}

enum ChildProgress: Equatable {
    case running
    case pipeClosed
    case exited(Int32)
}

enum ActiveInput: Equatable {
    case pipe
    case child(ChildProgress)
}

enum ShowState: Equatable {
    case pending(ActiveInput)
    case streaming(ActiveInput)
    case idle(code: Int32)
    case done(code: Int32)
}

enum ShowEvent: Equatable {
    case output(bytes: Int)
    case pipeEOF
    case childExited(code: Int32)
    case dismiss
    case signal
}

enum ShowEffect: Equatable {
    case showWindow
    case updateTitle
    case scrollToTarget
    case hideWindow
    case killGroup
    case exit(Int32)
}

struct ShowMachine {
    private(set) var state: ShowState

    init(quiet: Bool, hasChild: Bool) {
        let input: ActiveInput = hasChild ? .child(.running) : .pipe
        self.state = quiet ? .pending(input) : .streaming(input)
    }

    mutating func step(_ event: ShowEvent) -> [ShowEffect] {
        switch (state, event) {
        // Pending (-q pre-AppKit)
        case (.pending(let input), .output(let n)):
            guard n > 0 else { return [] }
            if case .child(.pipeClosed) = input {
                preconditionFailure("output after pipeClosed in pending")
            }
            state = .streaming(input)
            return [.showWindow, .updateTitle]

        case (.pending(.pipe), .pipeEOF):
            state = .done(code: 0)
            return [.exit(0)]

        case (.pending(.child(.running)), .pipeEOF):
            state = .pending(.child(.pipeClosed))
            return []

        case (.pending(.child(.exited(let code))), .pipeEOF):
            state = .done(code: code)
            return [.exit(code)]

        case (.pending(.child(.running)), .childExited(let code)):
            if code != 0 {
                state = .streaming(.child(.exited(code)))
                return [.showWindow, .updateTitle]
            }
            state = .pending(.child(.exited(0)))
            return []

        case (.pending(.child(.pipeClosed)), .childExited(let code)):
            if code == 0 {
                state = .done(code: 0)
                return [.exit(0)]
            }
            state = .idle(code: code)
            return [.showWindow, .updateTitle, .scrollToTarget]

        case (.pending(.pipe), .signal):
            state = .done(code: 130)
            return [.exit(130)]

        case (.pending(.child), .signal):
            state = .done(code: 130)
            return [.killGroup, .exit(130)]

        // Streaming (window visible, input/child active)
        case (.streaming(let input), .output):
            if case .child(.pipeClosed) = input {
                preconditionFailure("output after pipeClosed in streaming")
            }
            return []

        case (.streaming(.pipe), .pipeEOF):
            state = .idle(code: 0)
            return [.updateTitle, .scrollToTarget]

        case (.streaming(.child(.running)), .pipeEOF):
            state = .streaming(.child(.pipeClosed))
            return [.updateTitle, .scrollToTarget]

        case (.streaming(.child(.exited(let code))), .pipeEOF):
            state = .idle(code: code)
            return [.updateTitle, .scrollToTarget]

        case (.streaming(.child(.running)), .childExited(let code)):
            state = .streaming(.child(.exited(code)))
            return [.updateTitle]

        case (.streaming(.child(.pipeClosed)), .childExited(let code)):
            state = .idle(code: code)
            return [.updateTitle]

        case (.streaming(.pipe), .dismiss):
            state = .done(code: 0)
            return [.hideWindow, .exit(0)]

        case (.streaming(.pipe), .signal):
            state = .done(code: 130)
            return [.hideWindow, .exit(130)]

        case (.streaming(.child), .dismiss), (.streaming(.child), .signal):
            state = .done(code: 130)
            return [.hideWindow, .killGroup, .exit(130)]

        // Idle (window visible, EOF & child done)
        case (.idle(let code), .dismiss):
            state = .done(code: code)
            return [.hideWindow, .exit(code)]

        case (.idle, .signal):
            state = .done(code: 130)
            return [.hideWindow, .exit(130)]

        // Terminal state ignores late events.
        case (.done, _):
            return []

        case (.pending(.pipe), .childExited),
             (.streaming(.pipe), .childExited),
             (.idle, .output), (.idle, .pipeEOF), (.idle, .childExited),
             (.pending, .dismiss),
             (.pending(.child(.pipeClosed)), .pipeEOF),
             (.pending(.child(.exited)), .childExited),
             (.streaming(.child(.pipeClosed)), .pipeEOF),
             (.streaming(.child(.exited)), .childExited):
            preconditionFailure("illegal ShowMachine transition: state=\(state) event=\(event)")
        }
    }
}

func formatShowStatus(state: ShowState, truncated: Bool) -> String {
    var tags: [String] = []
    switch state {
    case .pending, .done:
        break
    case .streaming(.pipe):
        tags.append("reading")
    case .streaming(.child(.running)), .streaming(.child(.pipeClosed)):
        tags.append("running")
    case .streaming(.child(.exited(let code))):
        if code != 0 { tags.append("exit \(code)") }
        tags.append("pipe open")
    case .idle(let code):
        if code != 0 {
            tags.append("exit \(code)")
        }
    }
    if truncated {
        tags.append("truncated")
    }
    return tags.isEmpty ? "" : "[\(tags.joined(separator: ", "))]"
}

struct OutputBuffer {
    let maxBytes: Int
    private(set) var storedBytes: Int = 0
    private(set) var truncated: Bool = false
    private var carry: [UInt8] = []

    init(maxBytes: Int = 4 << 20) {
        self.maxBytes = maxBytes
        self.carry.reserveCapacity(3)
    }

    mutating func append(_ chunk: [UInt8]) -> String {
        chunk.withUnsafeBufferPointer { append($0) }
    }

    mutating func append(_ chunk: UnsafeBufferPointer<UInt8>) -> String {
        guard !chunk.isEmpty, !truncated else { return "" }

        let remaining = maxBytes - storedBytes
        let take: Int
        if chunk.count > remaining {
            take = remaining
            truncated = true
        } else {
            take = chunk.count
        }
        storedBytes += take

        var combined: [UInt8]
        if carry.isEmpty {
            combined = Array(chunk[0..<take])
        } else {
            combined = carry
            combined.append(contentsOf: chunk[0..<take])
            carry.removeAll(keepingCapacity: true)
        }

        if truncated {
            return decodeSafe(combined)
        }

        let hold = trailingIncompleteUTF8Count(combined)
        if hold > 0 {
            let cut = combined.count - hold
            carry.append(contentsOf: combined[cut..<combined.count])
            return cut == 0 ? "" : decodeSafe(combined[0..<cut])
        }
        return decodeSafe(combined)
    }

    mutating func finish() -> String {
        guard !carry.isEmpty else { return "" }
        let rest = carry
        carry.removeAll(keepingCapacity: false)
        return decodeSafe(rest)
    }

    private func decodeSafe<C: Collection>(_ bytes: C) -> String where C.Element == UInt8 {
        if bytes.contains(0) {
            let sanitized = bytes.map { $0 == 0 ? 0xFF : $0 }
            return String(decoding: sanitized, as: UTF8.self)
        }
        return String(decoding: bytes, as: UTF8.self)
    }
}

private func trailingIncompleteUTF8Count(_ bytes: [UInt8]) -> Int {
    let n = bytes.count
    guard n > 0, bytes[n - 1] >= 0x80 else { return 0 }

    var cont = 0
    var idx = n - 1
    while idx >= 0 && cont < 3 && (bytes[idx] & 0xC0) == 0x80 {
        cont += 1
        idx -= 1
    }
    guard idx >= 0 else { return 0 }

    let expected: Int
    switch bytes[idx] {
    case 0xC2...0xDF: expected = 2
    case 0xE0...0xEF: expected = 3
    case 0xF0...0xF4: expected = 4
    default: return 0
    }
    let have = n - idx
    return have < expected ? have : 0
}

struct TextSpan: Equatable {
    let location: Int
    let length: Int
}

struct LineSelection: Equatable {
    let location: Int
    let startLineLength: Int
    let length: Int
}

private func scanLineBounds(
    in scalars: String.UnicodeScalarView,
    from start: String.UnicodeScalarView.Index
) -> (rawEnd: String.UnicodeScalarView.Index, trimmedEnd: String.UnicodeScalarView.Index) {
    var p = start
    while p < scalars.endIndex && scalars[p] != "\n" {
        p = scalars.index(after: p)
    }
    var trimmed = p
    if trimmed > start {
        let prev = scalars.index(before: trimmed)
        if scalars[prev] == "\r" { trimmed = prev }
    }
    return (p, trimmed)
}

func lineUTF16Selection(in text: String, range: LineRange) -> LineSelection? {
    guard range.start >= 1, range.end >= range.start else { return nil }
    let scalars = text.unicodeScalars
    let utf16 = text.utf16
    var currentLine = 1
    var i = scalars.startIndex

    while currentLine < range.start {
        guard i < scalars.endIndex else { return nil }
        if scalars[i] == "\n" { currentLine += 1 }
        i = scalars.index(after: i)
    }
    if i == scalars.endIndex && range.start > 1 { return nil }

    let startIdx = i
    var bounds = scanLineBounds(in: scalars, from: i)
    let firstEnd = bounds.trimmedEnd
    var lastEnd = bounds.trimmedEnd

    while currentLine < range.end && bounds.rawEnd < scalars.endIndex {
        i = scalars.index(after: bounds.rawEnd)
        if i == scalars.endIndex { break }
        currentLine += 1
        bounds = scanLineBounds(in: scalars, from: i)
        lastEnd = bounds.trimmedEnd
    }

    let startOff = utf16.distance(from: utf16.startIndex, to: startIdx)
    return LineSelection(
        location: startOff,
        startLineLength: utf16.distance(from: startIdx, to: firstEnd),
        length: utf16.distance(from: startIdx, to: lastEnd)
    )
}

func extractClickText(in text: String, utf16Index: Int, selection: TextSpan) -> (text: String, span: TextSpan)? {
    let utf16 = text.utf16
    let total = utf16.count
    guard total > 0 else { return nil }

    let scalars = text.unicodeScalars
    if selection.length > 0,
       selection.location >= 0,
       selection.location <= total,
       selection.length <= total - selection.location,
       utf16Index >= selection.location,
       utf16Index < selection.location + selection.length
    {
        let start = utf16.index(utf16.startIndex, offsetBy: selection.location)
        let end = utf16.index(start, offsetBy: selection.length)
        if let sStart = start.samePosition(in: scalars), let sEnd = end.samePosition(in: scalars) {
            return (String(scalars[sStart..<sEnd]), selection)
        }
        return nil
    }

    guard utf16Index >= 0, utf16Index < total else { return nil }
    let uIdx = utf16.index(utf16.startIndex, offsetBy: utf16Index)
    let scalarPos: String.UnicodeScalarView.Index
    if let exact = uIdx.samePosition(in: scalars) {
        scalarPos = exact
    } else {
        let prevU = utf16.index(before: uIdx)
        guard let exact = prevU.samePosition(in: scalars) else { return nil }
        scalarPos = exact
    }
    if scalars[scalarPos].properties.isWhitespace { return nil }

    var lo = scalarPos
    while lo > scalars.startIndex {
        let prev = scalars.index(before: lo)
        if scalars[prev].properties.isWhitespace { break }
        lo = prev
    }
    var hi = scalars.index(after: scalarPos)
    while hi < scalars.endIndex && !scalars[hi].properties.isWhitespace {
        hi = scalars.index(after: hi)
    }

    let loc = utf16.distance(from: utf16.startIndex, to: lo)
    let len = utf16.distance(from: lo, to: hi)
    return (String(scalars[lo..<hi]), TextSpan(location: loc, length: len))
}

struct ShowPoint: Equatable {
    let x: Double
    let y: Double
}

struct ShowRect: Equatable {
    let x: Double
    let y: Double
    let width: Double
    let height: Double

    var minX: Double { x }
    var minY: Double { y }
    var maxX: Double { x + width }
    var maxY: Double { y + height }

    func contains(_ p: ShowPoint) -> Bool {
        width > 0.0 && height > 0.0 && p.x >= minX && p.x < maxX && p.y >= minY && p.y < maxY
    }
}

func computePanelFrame(cursor: ShowPoint, visible: ShowRect) -> ShowRect {
    let margin = 12.0
    let w = min(760.0, max(240.0, visible.width - 2.0 * margin)).rounded(.down)
    let h = min(480.0, max(160.0, visible.height - 2.0 * margin)).rounded(.down)
    let loX = visible.minX + margin
    let hiX = max(loX, visible.maxX - w - margin)
    let loY = visible.minY + margin
    let hiY = max(loY, visible.maxY - h - margin)
    let x = min(max(cursor.x + 20.0, loX), hiX).rounded(.down)
    let y = min(max(cursor.y - 20.0 - h, loY), hiY).rounded(.down)
    return ShowRect(x: x, y: y, width: w, height: h)
}

private let showBorderWidth: Double = 2.0
private let showTagBarHeight: Double = 38.0
private let showHeaderPadX: Double = 14.0
private let showCloseBoxSize: Double = 12.0
private let showCloseBoxGap: Double = 10.0
private let showCloseBoxHitPad: Double = 3.0

struct ShowChromeLayout: Equatable {
    let tagBar: ShowRect
    let divider: ShowRect
    let closeBox: ShowRect
    let headerText: ShowRect
    let body: ShowRect
}

enum ShowChromeHit: Equatable {
    case closeBox
    case tagBar
}

func computeShowChromeLayout(width: Double, height: Double) -> ShowChromeLayout {
    let b = showBorderWidth
    let innerW = max(0.0, width - 2.0 * b)
    let innerH = max(0.0, height - 2.0 * b)
    let innerMaxY = b + innerH

    let tagH = showTagBarHeight
    let tagY = innerMaxY - tagH
    let tagBar = ShowRect(x: b, y: tagY, width: innerW, height: tagH)
    let divider = ShowRect(x: b, y: tagY, width: innerW, height: 1.0)

    let bandY = tagY + 1.0
    let bandH = tagH - 1.0
    let boxX = b + showHeaderPadX
    let boxY = bandY + ((bandH - showCloseBoxSize) / 2.0).rounded(.down)
    let closeBox = ShowRect(x: boxX, y: boxY, width: showCloseBoxSize, height: showCloseBoxSize)

    let textX = closeBox.maxX + showCloseBoxGap
    let textMaxX = b + innerW - showHeaderPadX
    let headerText = ShowRect(x: textX, y: bandY, width: max(0.0, textMaxX - textX), height: bandH)

    let body = ShowRect(x: b, y: b, width: innerW, height: max(0.0, innerH - tagH))
    return ShowChromeLayout(tagBar: tagBar, divider: divider, closeBox: closeBox, headerText: headerText, body: body)
}

func showChromeHit(at point: ShowPoint, layout: ShowChromeLayout) -> ShowChromeHit? {
    guard layout.tagBar.contains(point) else { return nil }
    let box = layout.closeBox
    let hitBox = ShowRect(
        x: box.minX - showCloseBoxHitPad,
        y: box.minY - showCloseBoxHitPad,
        width: box.width + 2.0 * showCloseBoxHitPad,
        height: box.height + 2.0 * showCloseBoxHitPad
    )
    if hitBox.contains(point) {
        return .closeBox
    }
    return .tagBar
}
