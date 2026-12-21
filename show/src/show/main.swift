import AppKit
import Darwin

private let maxDrainPerTurn = 64 << 10
private let bottomFollowSlop: CGFloat = 24
private let fallbackVisibleFrame = NSRect(x: 100, y: 100, width: 1200, height: 800)

private enum AcmePalette {
    static let bodyBg = dynamicHexColor(light: 0xFFFFEA, dark: 0x181814)
    static let bodyText = dynamicHexColor(light: 0x000000, dark: 0xECECE4)
    static let bodySelection = dynamicHexColor(light: 0xEEEE9E, dark: 0x3A3D28)
    static let tagBg = dynamicHexColor(light: 0xEAFFFF, dark: 0x162226)
    static let border = dynamicHexColor(light: 0x55AAAA, dark: 0x3E6E78)
    static let tagText = dynamicHexColor(light: 0x000000, dark: 0xE4F0F2)
    static let tagDimText = dynamicHexColor(light: 0x2A6666, dark: 0x84B6BF)
}

private func logicalWorkingDir() -> String? {
    var buf = [CChar](repeating: 0, count: Int(PATH_MAX))
    guard getcwd(&buf, buf.count) != nil else { return nil }
    let phys = String(cString: buf)
    if let raw = getenv("PWD") {
        let pwd = String(cString: raw)
        if pwd.hasPrefix("/") {
            var stPhys = stat()
            var stPwd = stat()
            if stat(phys, &stPhys) == 0 && stat(pwd, &stPwd) == 0
                && stPhys.st_dev == stPwd.st_dev && stPhys.st_ino == stPwd.st_ino
            {
                return pwd
            }
        }
    }
    return phys
}

private func nsRect(_ r: ShowRect) -> NSRect {
    NSRect(x: r.x, y: r.y, width: r.width, height: r.height)
}

private final class ShowPanel: NSPanel {
    var onDismiss: (() -> Void)?

    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { true }

    override func cancelOperation(_ sender: Any?) {
        onDismiss?()
    }
}

private final class ShowChromeView: NSView {
    private let scrollView: NSScrollView
    private let headerFont = NSFont.monospacedSystemFont(ofSize: 15, weight: .regular)
    private lazy var minTitleWidth: CGFloat = ceil(("M" as NSString).size(withAttributes: [.font: headerFont]).width)
    private lazy var titleAttrs: [NSAttributedString.Key: Any] = [
        .font: headerFont,
        .foregroundColor: AcmePalette.tagText,
        .paragraphStyle: singleLineParagraphStyle,
    ]
    private lazy var statusAttrs: [NSAttributedString.Key: Any] = [
        .font: headerFont,
        .foregroundColor: AcmePalette.tagDimText,
        .paragraphStyle: singleLineParagraphStyle,
    ]
    private var titleText: String = ""
    private var statusText: String = ""
    private var closePressed: Bool = false
    var onDismiss: (() -> Void)?

    override var isOpaque: Bool { true }

    init(frame: NSRect, scrollView: NSScrollView) {
        self.scrollView = scrollView
        super.init(frame: frame)
        addSubview(scrollView)
        layoutScrollView()
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) {
        fatalError("init(coder:) not used")
    }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool {
        true
    }

    override func shouldDelayWindowOrdering(for event: NSEvent) -> Bool {
        hitTestChrome(event: event) == .closeBox
    }

    func setHeader(title: String, status: String) {
        guard title != titleText || status != statusText else { return }
        titleText = title
        statusText = status
        needsDisplay = true
    }

    private func currentLayout() -> ShowChromeLayout {
        computeShowChromeLayout(width: Double(bounds.width), height: Double(bounds.height))
    }

    private func hitTestChrome(event: NSEvent, layout: ShowChromeLayout? = nil) -> ShowChromeHit? {
        let pt = convert(event.locationInWindow, from: nil)
        return showChromeHit(
            at: ShowPoint(x: Double(pt.x), y: Double(pt.y)),
            layout: layout ?? currentLayout()
        )
    }

    private func layoutScrollView() {
        scrollView.frame = nsRect(currentLayout().body)
    }

    override func resizeSubviews(withOldSize oldSize: NSSize) {
        layoutScrollView()
        needsDisplay = true
    }

    override func mouseDown(with event: NSEvent) {
        let layout = currentLayout()
        switch hitTestChrome(event: event, layout: layout) {
        case .closeBox:
            NSApp.preventWindowOrdering()
            closePressed = true
            needsDisplay = true
            var confirmed = false
            window?.trackEvents(
                matching: [.leftMouseDragged, .leftMouseUp],
                timeout: NSEvent.foreverDuration,
                mode: .eventTracking
            ) { ev, stop in
                guard let ev = ev else { stop.pointee = true; return }
                let inside = (self.hitTestChrome(event: ev, layout: layout) == .closeBox)
                if ev.type == .leftMouseUp {
                    confirmed = inside
                    stop.pointee = true
                } else if self.closePressed != inside {
                    self.closePressed = inside
                    self.needsDisplay = true
                }
            }
            if closePressed {
                closePressed = false
                needsDisplay = true
            }
            if confirmed {
                onDismiss?()
            }
        case .tagBar:
            window?.performDrag(with: event)
        case nil:
            super.mouseDown(with: event)
        }
    }

    override func draw(_ dirtyRect: NSRect) {
        let drawOpts: NSString.DrawingOptions = [.usesLineFragmentOrigin, .truncatesLastVisibleLine]
        let layout = currentLayout()
        let tagBar = nsRect(layout.tagBar)
        let divider = nsRect(layout.divider)
        let closeBox = nsRect(layout.closeBox)
        let headerText = nsRect(layout.headerText)
        let body = nsRect(layout.body)

        AcmePalette.border.setFill()
        bounds.fill()

        AcmePalette.bodyBg.setFill()
        body.fill()

        AcmePalette.tagBg.setFill()
        tagBar.fill()

        if divider.height > 0 {
            AcmePalette.border.setFill()
            divider.fill()
        }

        if closeBox.width > 0 && closeBox.height > 0 {
            AcmePalette.border.setFill()
            closeBox.fill()
            if !closePressed {
                AcmePalette.tagBg.setFill()
                closeBox.insetBy(dx: 2, dy: 2).fill()
            }
        }

        let availW = headerText.width
        var titleW = availW
        if !statusText.isEmpty && availW > 0 {
            let measured = ceil((statusText as NSString).size(withAttributes: statusAttrs).width)
            let drawStatusW = min(measured, availW)
            let statusRect = centeredLineRect(
                x: headerText.maxX - drawStatusW,
                bandY: headerText.minY,
                width: drawStatusW,
                bandH: headerText.height,
                font: headerFont
            )
            (statusText as NSString).draw(with: statusRect, options: drawOpts, attributes: statusAttrs, context: nil)
            titleW = max(0, availW - drawStatusW - 12)
        }

        if !titleText.isEmpty && titleW >= minTitleWidth {
            let titleRect = centeredLineRect(
                x: headerText.minX,
                bandY: headerText.minY,
                width: titleW,
                bandH: headerText.height,
                font: headerFont
            )
            (titleText as NSString).draw(with: titleRect, options: drawOpts, attributes: titleAttrs, context: nil)
        }
    }
}

private final class ShowTextView: NSTextView {
    var clickEnabled: Bool = false
    var onClickText: ((String) -> Void)?

    override func menu(for event: NSEvent) -> NSMenu? {
        let mods = event.modifierFlags.intersection([.command, .control, .option, .shift])
        if clickEnabled && event.type == .rightMouseDown && mods.isEmpty { return nil }
        return super.menu(for: event)
    }

    override func keyDown(with event: NSEvent) {
        let mods = event.modifierFlags.intersection([.shift, .control, .option, .command])
        if event.charactersIgnoringModifiers == " " {
            if mods.isEmpty { scrollPageDown(nil); return }
            if mods == .shift { scrollPageUp(nil); return }
        }
        super.keyDown(with: event)
    }

    override func rightMouseDown(with event: NSEvent) {
        let mods = event.modifierFlags.intersection([.command, .control, .option, .shift])
        guard clickEnabled && mods.isEmpty else {
            super.rightMouseDown(with: event)
            return
        }
        guard let lm = layoutManager, let tc = textContainer else { return }
        let local = convert(event.locationInWindow, from: nil)
        let origin = textContainerOrigin
        let pt = NSPoint(x: local.x - origin.x, y: local.y - origin.y)

        var fraction: CGFloat = 0
        let glyphIdx = lm.glyphIndex(for: pt, in: tc, fractionOfDistanceThroughGlyph: &fraction)
        guard glyphIdx < lm.numberOfGlyphs else { return }

        let glyphRect = lm.boundingRect(forGlyphRange: NSRange(location: glyphIdx, length: 1), in: tc)
        guard glyphRect.contains(pt) else { return }

        let charIdx = lm.characterIndexForGlyph(at: glyphIdx)
        let sel = selectedRange()
        let span = TextSpan(location: sel.location, length: sel.length)
        guard let hit = extractClickText(in: string, utf16Index: charIdx, selection: span) else {
            return
        }
        setSelectedRange(NSRange(location: hit.span.location, length: hit.span.length))
        onClickText?(hit.text)
    }
}

private final class ShowApp: NSObject {
    private enum Child {
        case none
        case running(pid: pid_t)
        case exitedUnreaped(pid: pid_t)
        case reaped
    }

    private let opts: ShowOpts
    private let stdinWasOpen: Bool
    private var machine: ShowMachine
    private var outputBuf = OutputBuffer()
    private let kq: Int32
    private var inputFD: Int32 = -1
    private var origStdinFlags: Int32?
    private var child: Child = .none
    private var readBuf = [UInt8](repeating: 0, count: 16384)
    private var pendingText = ""
    private var pendingLine: LineRange?

    private static let panelStyleMask: NSWindow.StyleMask = [.borderless, .resizable]

    private var prevApp: NSRunningApplication?
    private var panel: ShowPanel?
    private var chromeView: ShowChromeView?
    private var scrollView: NSScrollView?
    private var textView: ShowTextView?
    private var kqSource: DispatchSourceRead?

    private let bodyFont = NSFont.monospacedSystemFont(ofSize: 16, weight: .regular)

    private lazy var bodyParagraphStyle: NSParagraphStyle = {
        let cellW = ("M" as NSString).size(withAttributes: [.font: bodyFont]).width
        let ps = NSMutableParagraphStyle()
        ps.tabStops = []
        ps.defaultTabInterval = cellW * 8.0
        ps.lineSpacing = 4.5
        return ps
    }()

    private lazy var bodyAttrs: [NSAttributedString.Key: Any] = [
        .font: bodyFont,
        .foregroundColor: AcmePalette.bodyText,
        .paragraphStyle: bodyParagraphStyle,
    ]

    init(opts: ShowOpts, stdinWasOpen: Bool, kq: Int32) {
        self.opts = opts
        self.stdinWasOpen = stdinWasOpen
        self.machine = ShowMachine(quiet: opts.quiet, hasChild: !opts.argv.isEmpty)
        self.kq = kq
        self.pendingLine = opts.line
        super.init()
    }

    func start() -> Never {
        do {
            try keventRegister(kq, ident: UInt(SIGINT), filter: Int16(EVFILT_SIGNAL), flags: UInt16(EV_ADD))
            try keventRegister(kq, ident: UInt(SIGTERM), filter: Int16(EVFILT_SIGNAL), flags: UInt16(EV_ADD))

            var earlyExit: Int32?
            if opts.argv.isEmpty {
                var st = stat()
                if fstat(STDIN_FILENO, &st) != 0 {
                    throw PosixError(op: "fstat(stdin)", code: errno)
                }
                let kind = st.st_mode & S_IFMT
                if kind == S_IFIFO || kind == S_IFSOCK || isatty(STDIN_FILENO) != 0 {
                    inputFD = STDIN_FILENO
                    let curFlags = fcntl(inputFD, F_GETFL)
                    if curFlags >= 0 { origStdinFlags = curFlags }
                    try setNonBlocking(inputFD)
                    try keventRegister(kq, ident: UInt(inputFD), filter: Int16(EVFILT_READ), flags: UInt16(EV_ADD))
                } else {
                    // Regular files, heredocs, and /dev/null (EVFILT_READ returns EINVAL on /dev/null).
                    try readSyncStdin()
                }
            } else {
                let (pipeR, pipeW) = try makePipe()
                let stdinMode: SpawnStdin = (!stdinWasOpen || isatty(STDIN_FILENO) != 0) ? .devNull : .inherit
                let pid: pid_t
                do {
                    pid = try spawnProcess(argv: opts.argv, stdin: stdinMode, output: .mergedPipe(pipeW))
                    child = .running(pid: pid)
                } catch {
                    close(pipeR)
                    close(pipeW)
                    throw error
                }
                close(pipeW)
                inputFD = pipeR
                try setNonBlocking(inputFD)
                try keventRegister(kq, ident: UInt(inputFD), filter: Int16(EVFILT_READ), flags: UInt16(EV_ADD))
                do {
                    try keventRegister(
                        kq,
                        ident: UInt(pid),
                        filter: Int16(EVFILT_PROC),
                        flags: UInt16(EV_ADD | EV_ONESHOT),
                        fflags: noteExitFlags
                    )
                } catch let err as PosixError where err.code == ESRCH {
                    // Child already exited before EVFILT_PROC attached; peek status without reaping
                    // so the zombie keeps PGID pid reserved while any grandchild still holds the pipe.
                    if let code = peekExitedChildStatus(pid: pid) {
                        child = .exitedUnreaped(pid: pid)
                        earlyExit = code
                    } else {
                        earlyExit = reapChild() ?? 0
                    }
                }
            }

            if !opts.quiet && inputFD >= 0 {
                drainInput()
            }
            if let code = earlyExit {
                drainInput()
                apply(machine.step(.childExited(code: code)))
            }
            if !opts.quiet && panel == nil {
                bootAppKit()
            }

            // Phase 1 (-q pre-AppKit): wait on kqueue before touching WindowServer.
            var events = [KEvent](repeating: KEvent(), count: 8)
            while panel == nil {
                let n = kevent(kq, nil, 0, &events, Int32(events.count), nil)
                if n < 0 {
                    if errno == EINTR { continue }
                    throw PosixError(op: "kevent", code: errno)
                }
                handleEvents(events, count: Int(n))
            }

            NSApp.run()
            Foundation.exit(0)
        } catch {
            switch child {
            case .running(let pid), .exitedUnreaped(let pid):
                _ = kill(-pid, SIGKILL)
                reapChild()
            case .none, .reaped:
                break
            }
            closeInputFD()
            close(kq)
            writeAllFD(STDERR_FILENO, "show: \(error)\n")
            Foundation.exit(1)
        }
    }

    private func readSyncStdin() throws {
        var totalBytes = 0
        while !outputBuf.truncated {
            var err: Int32 = 0
            let n = readBuf.withUnsafeMutableBytes { ptr -> Int in
                guard let base = ptr.baseAddress else { return 0 }
                let r = read(STDIN_FILENO, base, ptr.count)
                if r < 0 { err = errno }
                return r
            }
            if n > 0 {
                totalBytes += n
                let decoded = readBuf.withUnsafeBufferPointer { buf in
                    outputBuf.append(UnsafeBufferPointer(rebasing: buf[0..<n]))
                }
                if !decoded.isEmpty { enqueueText(decoded) }
            } else if n == 0 {
                break
            } else if err == EINTR {
                continue
            } else {
                throw PosixError(op: "read(stdin)", code: err)
            }
        }
        let tail = outputBuf.finish()
        if !tail.isEmpty { enqueueText(tail) }
        if totalBytes > 0 { apply(machine.step(.output(bytes: totalBytes))) }
        apply(machine.step(.pipeEOF))
    }

    private func handleEvents(_ events: [KEvent], count: Int) {
        var sawRead = false
        var procStatus: Int32?
        var sawSignal = false

        for i in 0..<count {
            let ev = events[i]
            switch Int32(ev.filter) {
            case EVFILT_READ:
                sawRead = true
            case EVFILT_PROC:
                procStatus = decodeWaitStatus(Int32(ev.data & Int(NOTE_PDATAMASK)))
                if case .running(let pid) = child {
                    // Defer waitpid until pipeEOF or terminateChildGroup() so the zombie
                    // reserves PGID pid against reuse while grandchildren remain.
                    child = .exitedUnreaped(pid: pid)
                }
            case EVFILT_SIGNAL:
                sawSignal = true
            default:
                break
            }
        }

        if sawRead || procStatus != nil {
            drainInput()
        }
        if inputFD < 0, case .exitedUnreaped = child {
            reapChild()
        }
        if let code = procStatus {
            apply(machine.step(.childExited(code: code)))
        }
        if sawSignal {
            apply(machine.step(.signal))
        }
    }

    private func drainInput() {
        guard inputFD >= 0 else { return }
        let wasTruncated = outputBuf.truncated
        var totalBytes = 0
        var hitEOF = false

        while totalBytes < maxDrainPerTurn {
            var err: Int32 = 0
            let n = readBuf.withUnsafeMutableBytes { ptr -> Int in
                guard let base = ptr.baseAddress else { return 0 }
                let r = read(inputFD, base, ptr.count)
                if r < 0 { err = errno }
                return r
            }
            if n > 0 {
                totalBytes += n
                if !outputBuf.truncated {
                    let decoded = readBuf.withUnsafeBufferPointer { buf in
                        outputBuf.append(UnsafeBufferPointer(rebasing: buf[0..<n]))
                    }
                    if !decoded.isEmpty { enqueueText(decoded) }
                    if outputBuf.truncated && opts.argv.isEmpty {
                        hitEOF = true
                        break
                    }
                }
            } else if n == 0 {
                hitEOF = true
                break
            } else if err == EINTR {
                continue
            } else if err == EAGAIN || err == EWOULDBLOCK {
                break
            } else {
                hitEOF = true
                break
            }
        }

        if hitEOF {
            closeInputFD()
            if case .exitedUnreaped = child {
                reapChild()
            }
            let tail = outputBuf.finish()
            if !tail.isEmpty { enqueueText(tail) }
        }
        if totalBytes > 0 && !wasTruncated {
            apply(machine.step(.output(bytes: totalBytes)))
        }
        if outputBuf.truncated != wasTruncated {
            refreshTitle()
        }
        if hitEOF {
            apply(machine.step(.pipeEOF))
        }
    }

    private func enqueueText(_ chunk: String) {
        let wasEmpty = pendingText.isEmpty
        pendingText.append(chunk)
        if panel != nil && wasEmpty {
            DispatchQueue.main.async { [weak self] in
                self?.flushPendingText()
            }
        }
    }

    private func flushPendingText() {
        guard !pendingText.isEmpty, let tv = textView, let sv = scrollView, let storage = tv.textStorage else {
            return
        }
        let chunk = pendingText
        pendingText = ""

        let wasEmpty = (storage.length == 0)
        let atBottom = !wasEmpty
            && sv.contentView.bounds.minY > tv.textContainerInset.height + 1
            && sv.contentView.bounds.maxY >= tv.bounds.maxY - bottomFollowSlop
        storage.beginEditing()
        storage.append(NSAttributedString(string: chunk, attributes: bodyAttrs))
        storage.endEditing()
        if wasEmpty {
            tv.scroll(.zero)
        } else if atBottom {
            tv.scrollToEndOfDocument(nil)
        }
    }

    private func scrollToTargetLine() {
        guard let target = pendingLine, let tv = textView, let sv = scrollView else { return }
        pendingLine = nil
        flushPendingText()

        guard let sel = lineUTF16Selection(in: tv.string, range: target) else {
            tv.scrollToEndOfDocument(nil)
            return
        }
        let textLen = (tv.string as NSString).length
        let anchorLen = sel.startLineLength > 0 ? sel.startLineLength : (sel.location < textLen ? 1 : 0)
        let anchorRange = NSRange(location: sel.location, length: anchorLen)
        let selRange = NSRange(location: sel.location, length: sel.length)
        guard let lm = tv.layoutManager, let tc = tv.textContainer else { return }
        lm.ensureLayout(for: tc)
        let usedH = ceil(lm.usedRect(for: tc).maxY + tv.textContainerInset.height * 2.0)
        let docH = max(sv.contentSize.height, usedH)
        tv.frame = NSRect(origin: .zero, size: NSSize(width: sv.contentSize.width, height: docH))
        let anchorGlyphs = lm.glyphRange(forCharacterRange: anchorRange, actualCharacterRange: nil)
        let lineRect = lm.boundingRect(forGlyphRange: anchorGlyphs, in: tc)
        let maxY = max(0, docH - sv.contentSize.height)
        let padTop = max(0, sv.contentSize.height - lineRect.height) / 3.0
        let rawY = lineRect.minY + tv.textContainerOrigin.y - padTop
        sv.contentView.scroll(to: NSPoint(x: 0, y: min(maxY, max(0, rawY))))
        sv.reflectScrolledClipView(sv.contentView)
        if sel.length > 0 {
            tv.setSelectedRange(selRange)
        }
    }

    private func closeInputFD() {
        guard inputFD >= 0 else { return }
        let fd = inputFD
        inputFD = -1
        try? keventRegister(kq, ident: UInt(fd), filter: Int16(EVFILT_READ), flags: UInt16(EV_DELETE))
        if fd == STDIN_FILENO {
            if let fl = origStdinFlags {
                _ = fcntl(STDIN_FILENO, F_SETFL, fl)
                origStdinFlags = nil
            }
            let nullFD = open("/dev/null", O_RDONLY)
            if nullFD >= 0 {
                _ = dup2(nullFD, STDIN_FILENO)
                close(nullFD)
            }
        } else {
            close(fd)
        }
    }

    private func apply(_ effects: [ShowEffect]) {
        for eff in effects {
            switch eff {
            case .showWindow:
                if panel == nil { bootAppKit() }
            case .updateTitle:
                refreshTitle()
            case .scrollToTarget:
                if panel != nil { scrollToTargetLine() }
            case .hideWindow:
                hidePanelAndYieldFocus(panel, to: prevApp)
            case .killGroup:
                terminateChildGroup()
            case .exit(let code):
                finishAndExit(code)
            }
        }
    }

    @discardableResult
    private func reapChild() -> Int32? {
        let pid: pid_t
        switch child {
        case .running(let p), .exitedUnreaped(let p):
            pid = p
        case .none, .reaped:
            return nil
        }
        var st: Int32 = 0
        var r: pid_t
        repeat {
            r = waitpid(pid, &st, 0)
        } while r < 0 && errno == EINTR
        child = .reaped
        return r == pid ? decodeWaitStatus(st) : nil
    }

    private func peekExitedChildStatus(pid: pid_t) -> Int32? {
        var si = siginfo_t()
        var r: Int32
        repeat {
            r = waitid(P_PID, id_t(pid), &si, WEXITED | WNOWAIT)
        } while r < 0 && errno == EINTR
        guard r == 0 && si.si_pid == pid else { return nil }
        switch si.si_code {
        case CLD_EXITED:
            return si.si_status & 0xff
        case CLD_KILLED, CLD_DUMPED:
            return 128 + (si.si_status & 0x7f)
        default:
            return nil
        }
    }

    private func waitForLeaderExit(pid: pid_t, deadlineNs: UInt64) -> Bool {
        let wkq = kqueue()
        guard wkq >= 0 else { return false }
        defer { close(wkq) }
        do {
            try keventRegister(
                wkq,
                ident: UInt(pid),
                filter: Int16(EVFILT_PROC),
                flags: UInt16(EV_ADD | EV_ONESHOT),
                fflags: noteExitFlags
            )
        } catch let err as PosixError where err.code == ESRCH {
            return true
        } catch {
            // Unexpected kqueue registration failure; skip grace wait and escalate to SIGKILL.
            return false
        }
        var ev = KEvent()
        while true {
            let now = clock_gettime_nsec_np(CLOCK_UPTIME_RAW)
            if now >= deadlineNs { return false }
            let rem = deadlineNs - now
            var ts = timespec(tv_sec: Int(rem / 1_000_000_000), tv_nsec: Int(rem % 1_000_000_000))
            let n = kevent(wkq, nil, 0, &ev, 1, &ts)
            if n < 0 && errno == EINTR { continue }
            return n > 0
        }
    }

    private func waitForGroupEmpty(pgid: pid_t, deadlineNs: UInt64) -> Bool {
        while true {
            // On Darwin, kill(-pgid, 0) succeeds iff at least one live (non-zombie)
            // process remains in the group; once only the zombie leader remains, it fails.
            if kill(-pgid, 0) != 0 {
                return true
            }
            let now = clock_gettime_nsec_np(CLOCK_UPTIME_RAW)
            if now >= deadlineNs {
                return false
            }
            let rem = min(UInt64(10_000_000), deadlineNs - now)
            var req = timespec(tv_sec: 0, tv_nsec: Int(rem))
            _ = nanosleep(&req, nil)
        }
    }

    private func terminateChildGroup() {
        let graceNs: UInt64 = 200_000_000
        let deadline = clock_gettime_nsec_np(CLOCK_UPTIME_RAW) + graceNs
        switch child {
        case .none, .reaped:
            return
        case .running(let pid):
            _ = kill(-pid, SIGTERM)
            let leaderExited = waitForLeaderExit(pid: pid, deadlineNs: deadline)
            // Keep leader unreaped until any remaining members of -pid exit or receive SIGKILL
            // so the zombie reserves PGID pid against reuse.
            if !leaderExited || !waitForGroupEmpty(pgid: pid, deadlineNs: deadline) {
                _ = kill(-pid, SIGKILL)
            }
            reapChild()
        case .exitedUnreaped(let pid):
            // Leader is already a zombie holding PGID pid; give live descendants a grace window
            // before escalating to SIGKILL, and reap the leader last.
            if kill(-pid, SIGTERM) == 0 && !waitForGroupEmpty(pgid: pid, deadlineNs: deadline) {
                _ = kill(-pid, SIGKILL)
            }
            reapChild()
        }
    }

    private func finishAndExit(_ code: Int32) -> Never {
        if case .exitedUnreaped = child {
            reapChild()
        }
        closeInputFD()
        kqSource?.cancel()
        kqSource = nil
        close(kq)
        Foundation.exit(code)
    }

    private func refreshTitle() {
        guard let p = panel else { return }
        let status = formatShowStatus(state: machine.state, truncated: outputBuf.truncated)
        p.title = status.isEmpty ? opts.title : "\(opts.title) \(status)"
        chromeView?.setHeader(title: opts.title, status: status)
    }

    private func bootAppKit() {
        guard panel == nil else { return }

        if let front = NSWorkspace.shared.frontmostApplication,
           front.processIdentifier != getpid(),
           front.activationPolicy == .regular
        {
            prevApp = front
        }

        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)
        app.mainMenu = buildMenu()
        NotificationCenter.default.addObserver(
            forName: NSApplication.didResignActiveNotification,
            object: app,
            queue: .main
        ) { [weak self] _ in
            self?.prevApp = nil
        }

        let mouse = NSEvent.mouseLocation
        let screen = NSScreen.screens.first { NSMouseInRect(mouse, $0.frame, false) }
            ?? NSScreen.main
            ?? NSScreen.screens.first
        let vis = screen?.visibleFrame ?? fallbackVisibleFrame
        let target = computePanelFrame(
            cursor: ShowPoint(x: Double(mouse.x), y: Double(mouse.y)),
            visible: ShowRect(x: Double(vis.minX), y: Double(vis.minY), width: Double(vis.width), height: Double(vis.height))
        )
        let nsFrame = NSRect(x: target.x, y: target.y, width: target.width, height: target.height)

        let p = ShowPanel(
            contentRect: nsFrame,
            styleMask: Self.panelStyleMask,
            backing: .buffered,
            defer: false
        )
        p.contentMinSize = NSSize(width: 240, height: 120)
        p.isOpaque = true
        p.hasShadow = false
        p.backgroundColor = AcmePalette.bodyBg
        p.level = .floating
        p.hidesOnDeactivate = false
        p.collectionBehavior = [.moveToActiveSpace, .fullScreenAuxiliary, .transient]
        p.animationBehavior = .none
        p.onDismiss = { [weak self] in self?.dismiss() }
        if let cwd = logicalWorkingDir() {
            p.representedURL = URL(fileURLWithPath: cwd)
        }

        let sv = NSScrollView(frame: .zero)
        sv.hasVerticalScroller = true
        sv.autohidesScrollers = true
        sv.hasHorizontalScroller = false
        sv.borderType = .noBorder
        sv.drawsBackground = true
        sv.backgroundColor = AcmePalette.bodyBg

        let chrome = ShowChromeView(frame: NSRect(origin: .zero, size: nsFrame.size), scrollView: sv)
        chrome.onDismiss = { [weak self] in self?.dismiss() }

        let tv = ShowTextView(frame: NSRect(origin: .zero, size: sv.contentSize))
        tv.isEditable = false
        tv.isSelectable = true
        tv.isRichText = false
        tv.drawsBackground = true
        tv.backgroundColor = AcmePalette.bodyBg
        tv.textColor = AcmePalette.bodyText
        tv.insertionPointColor = AcmePalette.bodyText
        tv.selectedTextAttributes = [
            .backgroundColor: AcmePalette.bodySelection,
            .foregroundColor: AcmePalette.bodyText,
        ]
        tv.font = bodyFont
        tv.defaultParagraphStyle = bodyParagraphStyle
        tv.usesFindBar = true
        tv.isIncrementalSearchingEnabled = true
        tv.isAutomaticQuoteSubstitutionEnabled = false
        tv.isAutomaticDashSubstitutionEnabled = false
        tv.isAutomaticTextReplacementEnabled = false
        tv.isAutomaticSpellingCorrectionEnabled = false
        tv.isAutomaticLinkDetectionEnabled = false
        tv.isAutomaticDataDetectionEnabled = false
        tv.isContinuousSpellCheckingEnabled = false
        tv.isGrammarCheckingEnabled = false
        tv.textContainerInset = NSSize(width: 16, height: 14)
        tv.minSize = NSSize(width: 0, height: sv.contentSize.height)
        tv.maxSize = NSSize(width: CGFloat.greatestFiniteMagnitude, height: CGFloat.greatestFiniteMagnitude)
        tv.isVerticallyResizable = true
        tv.isHorizontallyResizable = false
        tv.autoresizingMask = [.width]
        tv.textContainer?.widthTracksTextView = true
        tv.clickEnabled = (opts.clickCmd != nil)
        tv.onClickText = { [weak self] text in self?.runClickCommand(text) }

        sv.documentView = tv
        p.contentView = chrome

        self.panel = p
        self.chromeView = chrome
        self.scrollView = sv
        self.textView = tv

        refreshTitle()
        flushPendingText()
        if inputFD < 0 {
            scrollToTargetLine()
        }

        let src = DispatchSource.makeReadSource(fileDescriptor: kq, queue: .main)
        src.setEventHandler { [weak self] in
            guard let self = self else { return }
            var evs = [KEvent](repeating: KEvent(), count: 8)
            var zero = timespec(tv_sec: 0, tv_nsec: 0)
            let n = kevent(self.kq, nil, 0, &evs, Int32(evs.count), &zero)
            if n > 0 { self.handleEvents(evs, count: Int(n)) }
        }
        src.resume()
        self.kqSource = src

        app.activate(ignoringOtherApps: true)
        p.makeKeyAndOrderFront(nil)
        p.makeFirstResponder(tv)
    }

    private func buildMenu() -> NSMenu {
        let main = NSMenu()

        let appItem = NSMenuItem()
        let appMenu = NSMenu()
        let quitItem = NSMenuItem(title: "Close", action: #selector(dismissAction(_:)), keyEquivalent: "q")
        quitItem.target = self
        appMenu.addItem(quitItem)
        appItem.submenu = appMenu
        main.addItem(appItem)

        let editItem = NSMenuItem()
        let editMenu = NSMenu(title: "Edit")
        editMenu.addItem(NSMenuItem(title: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c"))
        let copyClose = NSMenuItem(title: "Copy and Close", action: #selector(copyAndDismissAction(_:)), keyEquivalent: "\r")
        copyClose.keyEquivalentModifierMask = [.command]
        copyClose.target = self
        editMenu.addItem(copyClose)
        editMenu.addItem(NSMenuItem(title: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a"))
        editMenu.addItem(NSMenuItem.separator())

        let findItem = NSMenuItem(title: "Find", action: #selector(NSTextView.performFindPanelAction(_:)), keyEquivalent: "f")
        findItem.tag = Int(NSTextFinder.Action.showFindInterface.rawValue)
        editMenu.addItem(findItem)

        let findNext = NSMenuItem(title: "Find Next", action: #selector(NSTextView.performFindPanelAction(_:)), keyEquivalent: "g")
        findNext.tag = Int(NSTextFinder.Action.nextMatch.rawValue)
        editMenu.addItem(findNext)

        let findPrev = NSMenuItem(title: "Find Previous", action: #selector(NSTextView.performFindPanelAction(_:)), keyEquivalent: "G")
        findPrev.tag = Int(NSTextFinder.Action.previousMatch.rawValue)
        editMenu.addItem(findPrev)

        editItem.submenu = editMenu
        main.addItem(editItem)

        let winItem = NSMenuItem()
        let winMenu = NSMenu(title: "Window")
        let closeItem = NSMenuItem(title: "Close", action: #selector(dismissAction(_:)), keyEquivalent: "w")
        closeItem.target = self
        winMenu.addItem(closeItem)
        winItem.submenu = winMenu
        main.addItem(winItem)

        return main
    }

    @objc private func dismissAction(_ sender: Any?) {
        dismiss()
    }

    @objc private func copyAndDismissAction(_ sender: Any?) {
        if let tv = textView {
            let sel = tv.selectedRange()
            let full = tv.string
            let text: String? = (sel.length > 0)
                ? Range(sel, in: full).map { String(full[$0]) }
                : (full.isEmpty ? nil : full)
            if let text = text, !text.isEmpty {
                let pb = NSPasteboard.general
                pb.clearContents()
                pb.setString(text, forType: .string)
            }
        }
        dismiss()
    }

    private func dismiss() {
        apply(machine.step(.dismiss))
    }

    private func runClickCommand(_ text: String) {
        guard let click = opts.clickCmd else { return }
        do {
            try dispatchShell(command: click, input: Data(text.utf8)) { code, errText in
                guard code != 0, code != 130 else { return }
                let msg = firstNonBlankLine(errText) ?? "exit \(code)"
                writeAllFD(STDERR_FILENO, "show: click: \(msg)\n")
                DispatchQueue.main.async { NSSound.beep() }
            }
        } catch {
            writeAllFD(STDERR_FILENO, "show: click: \(error)\n")
            NSSound.beep()
        }
    }
}

signal(SIGINT, SIG_IGN)
signal(SIGTERM, SIG_IGN)
signal(SIGPIPE, SIG_IGN)

let stdinWasOpen = ensureStdioOpen()

do {
    let envClick = getenv("SHOW_CLICK").map { String(cString: $0) }
    let envHomeRaw = getenv("HOME").map { String(cString: $0) }
    let envHome = (envHomeRaw?.isEmpty == false) ? envHomeRaw! : NSHomeDirectory()
    let action = try parseShowArgs(
        Array(CommandLine.arguments.dropFirst()),
        envClick: envClick,
        stdinTTY: stdinWasOpen && isatty(STDIN_FILENO) != 0
    )
    switch action {
    case .help:
        writeAllFD(STDOUT_FILENO, showUsageText + "\n")
        Foundation.exit(0)
    case .run(let opts):
        if let dir = opts.wdir {
            let expanded = expandTilde(dir, home: envHome)
            if chdir(expanded) != 0 {
                throw PosixError(op: "chdir \(expanded)", code: errno)
            }
            let absDir: String
            if expanded.hasPrefix("/") {
                absDir = URL(fileURLWithPath: expanded).standardized.path
            } else {
                var buf = [CChar](repeating: 0, count: Int(PATH_MAX))
                absDir = (getcwd(&buf, buf.count) != nil) ? String(cString: buf) : expanded
            }
            _ = setenv("PWD", absDir, 1)
        }
        let kq = kqueue()
        if kq < 0 {
            writeAllFD(STDERR_FILENO, "show: kqueue failed\n")
            Foundation.exit(1)
        }
        let driver = ShowApp(opts: opts, stdinWasOpen: stdinWasOpen, kq: kq)
        driver.start()
    }
} catch let err as UsageError {
    writeAllFD(STDERR_FILENO, "show: \(err)\n")
    Foundation.exit(2)
} catch {
    writeAllFD(STDERR_FILENO, "show: \(error)\n")
    Foundation.exit(1)
}
