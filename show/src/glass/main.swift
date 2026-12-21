import AppKit
import ApplicationServices
import Carbon.HIToolbox
import Darwin
import Dispatch
import Foundation

private let glassMaxBytes = 4 << 20
private let glassHotkeySignature: OSType = 0x474C5353 // "GLSS"
private let glassPaletteHotkeyID: UInt32 = 1
private let triggerModsMask: CGEventFlags = [.maskCommand, .maskControl, .maskAlternate, .maskShift]
// CGEvent mouseEventButtonNumber: 0=left, 1=right, 2=middle, 3=back, 4=forward.
private let forwardMouseButtonNumber: Int64 = 4
private let fallbackVisibleRect = GlassRect(x: 0, y: 0, width: 1440, height: 900)
private let concealedPasteboardTypes: Set<NSPasteboard.PasteboardType> = [
    NSPasteboard.PasteboardType("org.nspasteboard.ConcealedType"),
    NSPasteboard.PasteboardType("org.nspasteboard.TransientType"),
]

private func copyAXString(_ el: AXUIElement, _ attr: String) -> String? {
    var val: CFTypeRef?
    guard AXUIElementCopyAttributeValue(el, attr as CFString, &val) == .success,
          let s = val as? String, !s.isEmpty
    else {
        return nil
    }
    return s
}

private func asAXUIElement(_ ref: CFTypeRef?) -> AXUIElement? {
    guard let r = ref, CFGetTypeID(r) == AXUIElementGetTypeID() else { return nil }
    return (r as! AXUIElement)
}

private func probeDocumentPath(_ path: String) -> DocumentPathKind? {
    var st = stat()
    guard stat(path, &st) == 0 else { return nil }
    switch st.st_mode & S_IFMT {
    case S_IFDIR:
        return access(path, X_OK) == 0 ? .searchableDir : nil
    case S_IFREG:
        return .file
    default:
        return nil
    }
}

private func currentLocalHostName() -> String {
    var buf = [CChar](repeating: 0, count: Int(MAXHOSTNAMELEN) + 1)
    guard gethostname(&buf, buf.count - 1) == 0 else { return "" }
    return String(cString: buf)
}

private func readFocusedWindowCwd(appPID: pid_t) -> String? {
    let axApp = AXUIElementCreateApplication(appPID)
    AXUIElementSetMessagingTimeout(axApp, 0.2)
    var winRef: CFTypeRef?
    guard AXUIElementCopyAttributeValue(axApp, kAXFocusedWindowAttribute as CFString, &winRef) == .success,
          let win = asAXUIElement(winRef)
    else {
        return nil
    }
    AXUIElementSetMessagingTimeout(win, 0.2)
    guard let doc = copyAXString(win, kAXDocumentAttribute) else {
        return nil
    }
    return resolveDocumentWorkingDir(doc, localHost: currentLocalHostName(), probe: probeDocumentPath)
}

private func readFocusedAXSelection(prevPID: pid_t?, selfPID: pid_t) -> AXReadResult {
    var focusedEl: AXUIElement?
    var focusedPID: pid_t?
    let sys = AXUIElementCreateSystemWide()
    AXUIElementSetMessagingTimeout(sys, 0.2)
    var focRef: CFTypeRef?
    if AXUIElementCopyAttributeValue(sys, kAXFocusedUIElementAttribute as CFString, &focRef) == .success,
       let cand = asAXUIElement(focRef)
    {
        var candPID: pid_t = 0
        if AXUIElementGetPid(cand, &candPID) == .success && candPID != selfPID {
            focusedEl = cand
            focusedPID = candPID
        }
    }
    if focusedEl == nil, let pid = prevPID, pid != selfPID {
        let axApp = AXUIElementCreateApplication(pid)
        AXUIElementSetMessagingTimeout(axApp, 0.2)
        focRef = nil
        if AXUIElementCopyAttributeValue(axApp, kAXFocusedUIElementAttribute as CFString, &focRef) == .success,
           let cand = asAXUIElement(focRef)
        {
            var candPID: pid_t = 0
            if AXUIElementGetPid(cand, &candPID) == .success && candPID != selfPID {
                focusedEl = cand
                focusedPID = candPID
            }
        }
    }

    if let el = focusedEl {
        AXUIElementSetMessagingTimeout(el, 0.2)
        var subVal: CFTypeRef?
        let subErr = AXUIElementCopyAttributeValue(el, kAXSubroleAttribute as CFString, &subVal)
        switch subErr {
        case .success:
            if (subVal as? String) == (kAXSecureTextFieldSubrole as String) {
                return .abort
            }
        case .attributeUnsupported, .noValue:
            break
        default:
            return .abort
        }
    }

    let docPID = focusedPID ?? ((prevPID != selfPID) ? prevPID : nil)
    let cwd = docPID.flatMap { readFocusedWindowCwd(appPID: $0) }

    guard let el = focusedEl else { return .empty(cwd: cwd) }

    if let s = copyAXString(el, kAXSelectedTextAttribute) {
        return s.utf8.count <= glassMaxBytes ? .selection(s, cwd: cwd) : .abort
    }

    var rangeRef: CFTypeRef?
    if AXUIElementCopyAttributeValue(el, kAXSelectedTextRangeAttribute as CFString, &rangeRef) == .success,
       let rVal = rangeRef, CFGetTypeID(rVal) == AXValueGetTypeID()
    {
        var cfRange = CFRange()
        if AXValueGetValue(rVal as! AXValue, .cfRange, &cfRange), cfRange.length > 0 {
            if cfRange.length > glassMaxBytes { return .abort }
            var strRef: CFTypeRef?
            if AXUIElementCopyParameterizedAttributeValue(
                el, kAXStringForRangeParameterizedAttribute as CFString, rVal, &strRef
            ) == .success, let s = strRef as? String, !s.isEmpty {
                return s.utf8.count <= glassMaxBytes ? .selection(s, cwd: cwd) : .abort
            }
        }
    }

    var markerRef: CFTypeRef?
    if AXUIElementCopyAttributeValue(el, kAXSelectedTextMarkerRangeAttribute as CFString, &markerRef) == .success,
       let mVal = markerRef
    {
        var strRef: CFTypeRef?
        if AXUIElementCopyParameterizedAttributeValue(
            el, kAXStringForTextMarkerRangeParameterizedAttribute as CFString, mVal, &strRef
        ) == .success, let s = strRef as? String, !s.isEmpty {
            return s.utf8.count <= glassMaxBytes ? .selection(s, cwd: cwd) : .abort
        }
    }

    return .empty(cwd: cwd)
}

private func readSnarfText() -> String {
    let pb = NSPasteboard.general
    let before = pb.changeCount
    if let types = pb.types, !concealedPasteboardTypes.isDisjoint(with: types) {
        return ""
    }
    guard let s = pb.string(forType: .string), s.utf8.count <= glassMaxBytes else {
        return ""
    }
    return pb.changeCount == before ? s : ""
}

private enum RioPalette {
    static let bg = dynamicHexColor(light: 0xEAFFEA, dark: 0x161E18)
    static let headerBg = dynamicHexColor(light: 0xD8F2D8, dark: 0x1E2B20)
    static let border = dynamicHexColor(light: 0x448844, dark: 0x4E8A54)
    static let text = dynamicHexColor(light: 0x000000, dark: 0xE8F2E8)
    static let dimText = dynamicHexColor(light: 0x285828, dark: 0x88B888)
    static let selectedBg = dynamicHexColor(light: 0x3D7A3D, dark: 0x376B3C)
    static let selectedText = dynamicHexColor(light: 0xFFFFFF, dark: 0xFFFFFF)
    static let selectedKey = dynamicHexColor(light: 0xD8F2D8, dark: 0xC8E8CA)
}

private final class StripContentView: NSView {
    var actions: [GlassAction] = []
    var stripInfo: StripInfo?
    var onHover: ((Int?) -> Void)?
    var onSelectAction: ((Int) -> Void)?
    var onDismiss: (() -> Void)?

    private var trackingArea: NSTrackingArea?

    override var acceptsFirstResponder: Bool { true }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let ta = trackingArea { removeTrackingArea(ta) }
        let ta = NSTrackingArea(
            rect: bounds,
            options: [.mouseMoved, .mouseEnteredAndExited, .activeInKeyWindow, .inVisibleRect],
            owner: self,
            userInfo: nil
        )
        addTrackingArea(ta)
        trackingArea = ta
    }

    func apply(info: StripInfo, actions: [GlassAction]) {
        self.stripInfo = info
        self.actions = actions
        needsDisplay = true
    }

    private func rowIndexForLocalPoint(_ pt: NSPoint) -> Int? {
        let localFrame = GlassRect(x: 0, y: 0, width: Double(bounds.width), height: Double(bounds.height))
        return stripRowIndex(
            at: GlassPoint(x: Double(pt.x), y: Double(pt.y)),
            frame: localFrame,
            actionCount: actions.count
        )
    }

    private func stepHover(_ delta: Int) {
        guard !actions.isEmpty else { return }
        let cur = stripInfo?.hoveredIndex ?? (delta > 0 ? -1 : 0)
        onHover?((cur + delta + actions.count) % actions.count)
    }

    override func mouseEntered(with event: NSEvent) {
        if let idx = rowIndexForLocalPoint(convert(event.locationInWindow, from: nil)) {
            onHover?(idx)
        }
    }

    override func mouseMoved(with event: NSEvent) {
        if let idx = rowIndexForLocalPoint(convert(event.locationInWindow, from: nil)) {
            onHover?(idx)
        }
    }

    override func mouseExited(with event: NSEvent) {
        onHover?(nil)
    }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }

    override func mouseDown(with event: NSEvent) {
        if let idx = rowIndexForLocalPoint(convert(event.locationInWindow, from: nil)) {
            onHover?(idx)
        }
    }

    override func mouseDragged(with event: NSEvent) {
        onHover?(rowIndexForLocalPoint(convert(event.locationInWindow, from: nil)))
    }

    // Act on mouseUp so WindowServer finishes its deferred-activation click ordering before orderOut(nil).
    override func mouseUp(with event: NSEvent) {
        if actions.isEmpty {
            onDismiss?()
            return
        }
        if let idx = rowIndexForLocalPoint(convert(event.locationInWindow, from: nil)) {
            onSelectAction?(idx)
        }
    }

    override func keyDown(with event: NSEvent) {
        guard let info = stripInfo else {
            super.keyDown(with: event)
            return
        }
        let mods = event.modifierFlags.intersection([.command, .control, .option, .shift])
        switch event.keyCode {
        case UInt16(kVK_Escape):
            onDismiss?(); return
        case UInt16(kVK_Return), UInt16(kVK_ANSI_KeypadEnter):
            if actions.isEmpty {
                onDismiss?()
            } else if let idx = info.hoveredIndex {
                onSelectAction?(idx)
            }
            return
        case UInt16(kVK_DownArrow):
            stepHover(1); return
        case UInt16(kVK_UpArrow):
            stepHover(-1); return
        default:
            break
        }

        if mods.isSubset(of: [.shift, .option]) {
            if let chars = event.charactersIgnoringModifiers?.lowercased(),
               chars.count == 1,
               let ch = chars.first,
               let idx = actions.firstIndex(where: { $0.key == ch })
            {
                onSelectAction?(idx)
                return
            }
            if let idx = actions.firstIndex(where: { mnemonicKeyCode($0.key) == event.keyCode }) {
                onSelectAction?(idx)
                return
            }
        }
        super.keyDown(with: event)
    }

    override func draw(_ dirtyRect: NSRect) {
        let drawOpts: NSString.DrawingOptions = [.usesLineFragmentOrigin, .truncatesLastVisibleLine]
        let borderW = CGFloat(stripBorderWidth)

        RioPalette.border.setFill()
        bounds.fill()

        let inner = bounds.insetBy(dx: borderW, dy: borderW)
        RioPalette.bg.setFill()
        inner.fill()

        guard let info = stripInfo else { return }

        let headerH = CGFloat(stripHeaderHeight)
        let headerY = inner.maxY - headerH
        RioPalette.headerBg.setFill()
        NSRect(x: inner.minX, y: headerY, width: inner.width, height: headerH).fill()

        if !actions.isEmpty {
            RioPalette.border.setFill()
            NSRect(x: inner.minX, y: headerY, width: inner.width, height: 1).fill()
        }

        let headerPrefixFont = NSFont.monospacedSystemFont(ofSize: 15, weight: .semibold)
        let headerBodyFont = NSFont.monospacedSystemFont(ofSize: 15, weight: .regular)
        let headerText = formatSourcePreview(info.input)
        let headerAttrStr = NSMutableAttributedString()
        if let colonRange = headerText.range(of: ": ") {
            let prefix = String(headerText[..<colonRange.upperBound])
            let body = String(headerText[colonRange.upperBound...])
            headerAttrStr.append(NSAttributedString(string: prefix, attributes: [
                .font: headerPrefixFont,
                .foregroundColor: RioPalette.dimText,
                .paragraphStyle: singleLineParagraphStyle,
            ]))
            headerAttrStr.append(NSAttributedString(string: body, attributes: [
                .font: headerBodyFont,
                .foregroundColor: RioPalette.text,
                .paragraphStyle: singleLineParagraphStyle,
            ]))
        } else {
            headerAttrStr.append(NSAttributedString(string: headerText, attributes: [
                .font: headerBodyFont,
                .foregroundColor: RioPalette.dimText,
                .paragraphStyle: singleLineParagraphStyle,
            ]))
        }
        let headerTextRect = centeredLineRect(
            x: inner.minX + 14,
            bandY: headerY + (actions.isEmpty ? 0 : 1),
            width: inner.width - 28,
            bandH: headerH - (actions.isEmpty ? 0 : 1),
            font: headerBodyFont
        )
        headerAttrStr.draw(with: headerTextRect, options: drawOpts, context: nil)

        let rowH = CGFloat(stripRowHeight)
        let keyFont = NSFont.monospacedSystemFont(ofSize: 16, weight: .bold)
        let titleFont = NSFont.monospacedSystemFont(ofSize: 16, weight: .regular)

        for (i, action) in actions.enumerated() {
            let rowY = headerY - CGFloat(i + 1) * rowH
            let rowRect = NSRect(x: inner.minX, y: rowY, width: inner.width, height: rowH)
            let selected = (info.hoveredIndex == i)
            if selected {
                RioPalette.selectedBg.setFill()
                rowRect.fill()
            }

            let keyRect = centeredLineRect(x: inner.minX + 14, bandY: rowY, width: 22, bandH: rowH, font: keyFont)
            (String(action.key) as NSString).draw(
                with: keyRect,
                options: drawOpts,
                attributes: [
                    .font: keyFont,
                    .foregroundColor: selected ? RioPalette.selectedKey : RioPalette.dimText,
                    .paragraphStyle: singleLineParagraphStyle,
                ],
                context: nil
            )

            let titleRect = centeredLineRect(x: inner.minX + 42, bandY: rowY, width: inner.width - 56, bandH: rowH, font: titleFont)
            (action.title as NSString).draw(
                with: titleRect,
                options: drawOpts,
                attributes: [
                    .font: titleFont,
                    .foregroundColor: selected ? RioPalette.selectedText : RioPalette.text,
                    .paragraphStyle: singleLineParagraphStyle,
                ],
                context: nil
            )
        }
    }
}

private final class StripPanel: NSPanel {
    var onDismiss: (() -> Void)?

    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { false }

    override func cancelOperation(_ sender: Any?) {
        onDismiss?()
    }
}

private final class GlassApp: NSObject, NSApplicationDelegate, NSWindowDelegate {
    private let configPath: String
    private var config: GlassConfig
    private var lastConfigStamp: FileStamp?
    private var machine: GlassMachine

    private let axQueue = DispatchQueue(label: "local.glass.ax", qos: .userInteractive)
    private let selfPID = getpid()

    private var eventTap: CFMachPort?
    private var tapRunLoopSource: CFRunLoopSource?
    private var trustObserver: NSObjectProtocol?
    private var dirWatcher: DispatchSourceFileSystemObject?
    private var fileWatcher: DispatchSourceFileSystemObject?

    private var hotkeyHandlerRef: EventHandlerRef?
    private var paletteHotkeyRef: EventHotKeyRef?

    private var stripPanel: StripPanel?
    private var stripView: StripContentView?

    init(configPath: String, initialConfig: GlassConfig, initialStamp: FileStamp?, initialError: String?) {
        self.configPath = configPath
        self.config = initialConfig
        self.lastConfigStamp = initialStamp
        self.machine = GlassMachine(actionCount: initialConfig.actions.count, configError: initialError)
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        setupStripPanel()
        installHotkeyHandler()
        syncPaletteHotkey()
        startConfigWatcher()

        if AXIsProcessTrusted() {
            installEventTap()
        } else {
            let promptKey = kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String
            _ = AXIsProcessTrustedWithOptions([promptKey: true] as CFDictionary)
            writeAllFD(
                STDERR_FILENO,
                "glass: Accessibility permission required (System Settings -> Privacy & Security -> Accessibility)\n"
            )
            trustObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.didActivateApplicationNotification,
                object: nil,
                queue: .main
            ) { [weak self] _ in
                guard let self = self else { return }
                if AXIsProcessTrusted() {
                    if let obs = self.trustObserver {
                        NSWorkspace.shared.notificationCenter.removeObserver(obs)
                        self.trustObserver = nil
                    }
                    self.installEventTap()
                }
            }
        }
    }

    private func setupStripPanel() {
        let p = StripPanel(
            contentRect: NSRect(x: 0, y: 0, width: stripWidth, height: 120),
            styleMask: [.borderless],
            backing: .buffered,
            defer: false
        )
        p.level = .popUpMenu
        p.isOpaque = true
        p.backgroundColor = RioPalette.bg
        p.hasShadow = false
        p.hidesOnDeactivate = false
        p.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .transient]
        p.animationBehavior = .none
        p.delegate = self

        let view = StripContentView(frame: NSRect(x: 0, y: 0, width: stripWidth, height: 120))
        view.autoresizingMask = [.width, .height]
        view.onHover = { [weak self] idx in self?.stepMachine(.stripHover(index: idx), asyncEffects: false) }
        view.onSelectAction = { [weak self] idx in self?.stepMachine(.stripSelectAction(index: idx), asyncEffects: false) }
        view.onDismiss = { [weak self] in self?.stepMachine(.stripDismiss(restoreFocus: true), asyncEffects: false) }
        p.onDismiss = { [weak self] in self?.stepMachine(.stripDismiss(restoreFocus: true), asyncEffects: false) }

        p.contentView = view
        self.stripPanel = p
        self.stripView = view
    }

    func windowDidResignKey(_ notification: Notification) {
        if case .strip = machine.state {
            stepMachine(.stripDismiss(restoreFocus: false), asyncEffects: false)
        }
    }

    private func startConfigWatcher() {
        if dirWatcher == nil {
            let dir = (configPath as NSString).deletingLastPathComponent
            let fd = open(dir, O_EVTONLY)
            if fd >= 0 {
                let src = DispatchSource.makeFileSystemObjectSource(
                    fileDescriptor: fd,
                    eventMask: [.write, .rename, .delete, .attrib],
                    queue: .main
                )
                src.setEventHandler { [weak self] in
                    guard let self = self else { return }
                    let flags = src.data
                    if flags.contains(.delete) || flags.contains(.rename) {
                        self.dirWatcher?.cancel()
                        self.dirWatcher = nil
                    }
                    self.startConfigWatcher()
                    self.reloadConfigIfChanged()
                }
                src.setCancelHandler { close(fd) }
                src.resume()
                dirWatcher = src
            }
        }
        if fileWatcher == nil {
            let fd = open(configPath, O_EVTONLY)
            if fd >= 0 {
                let src = DispatchSource.makeFileSystemObjectSource(
                    fileDescriptor: fd,
                    eventMask: [.write, .extend, .rename, .delete, .attrib],
                    queue: .main
                )
                src.setEventHandler { [weak self] in
                    guard let self = self else { return }
                    let flags = src.data
                    if flags.contains(.delete) || flags.contains(.rename) {
                        self.fileWatcher?.cancel()
                        self.fileWatcher = nil
                        self.startConfigWatcher()
                    }
                    self.reloadConfigIfChanged()
                }
                src.setCancelHandler { close(fd) }
                src.resume()
                fileWatcher = src
            }
        }
    }

    private func reloadConfigIfChanged() {
        if dirWatcher == nil || fileWatcher == nil { startConfigWatcher() }
        let stamp = fileStamp(configPath)
        if stamp == lastConfigStamp && machine.configError == nil { return }
        lastConfigStamp = stamp
        do {
            let next = try readActionsConfigFile(configPath)
            guard next != config || machine.configError != nil else { return }
            let cancelEffects = machine.setConfig(actionCount: next.actions.count, error: nil)
            apply(cancelEffects, actions: config.actions, env: config.env)
            config = next
            syncPaletteHotkey()
        } catch {
            let msg = "\(error)"
            if machine.configError != msg {
                writeAllFD(STDERR_FILENO, "glass: reload \(configPath): \(msg)\n")
                let cancelEffects = machine.setConfig(actionCount: config.actions.count, error: msg)
                apply(cancelEffects, actions: config.actions, env: config.env)
            }
        }
    }

    private func installHotkeyHandler() {
        var spec = EventTypeSpec(
            eventClass: OSType(kEventClassKeyboard),
            eventKind: UInt32(kEventHotKeyPressed)
        )
        let refcon = Unmanaged.passUnretained(self).toOpaque()
        let status = InstallEventHandler(
            GetApplicationEventTarget(),
            { _, eventRef, userData -> OSStatus in
                guard let userData = userData else { return noErr }
                let app = Unmanaged<GlassApp>.fromOpaque(userData).takeUnretainedValue()
                var hkID = EventHotKeyID()
                let rc = GetEventParameter(
                    eventRef,
                    EventParamName(kEventParamDirectObject),
                    EventParamType(typeEventHotKeyID),
                    nil,
                    MemoryLayout<EventHotKeyID>.size,
                    nil,
                    &hkID
                )
                guard rc == noErr, hkID.signature == glassHotkeySignature, hkID.id == glassPaletteHotkeyID else {
                    return noErr
                }
                app.handlePaletteHotkey()
                return noErr
            },
            1,
            &spec,
            refcon,
            &hotkeyHandlerRef
        )
        if status != noErr {
            writeAllFD(STDERR_FILENO, "glass: InstallEventHandler failed: \(status)\n")
        }
    }

    private func syncPaletteHotkey() {
        if let ref = paletteHotkeyRef {
            _ = UnregisterEventHotKey(ref)
            paletteHotkeyRef = nil
        }
        guard let pal = config.paletteHotkey else { return }
        var ref: EventHotKeyRef?
        let hkID = EventHotKeyID(signature: glassHotkeySignature, id: glassPaletteHotkeyID)
        let rc = RegisterEventHotKey(pal.keyCode, pal.carbonModifiers, hkID, GetApplicationEventTarget(), 0, &ref)
        if rc == noErr {
            paletteHotkeyRef = ref
        } else {
            writeAllFD(STDERR_FILENO, "glass: RegisterEventHotKey(\(pal.raw)) failed: \(rc)\n")
        }
    }

    private func handlePaletteHotkey() {
        guard machine.held == nil else { return }
        if case .idle = machine.state {
            reloadConfigIfChanged()
        }
        let mouse = NSEvent.mouseLocation
        let pt = GlassPoint(x: Double(mouse.x), y: Double(mouse.y))
        stepMachine(
            .paletteHotkey(point: pt, visible: visibleRect(near: pt), prevPID: capturePrevPID()),
            asyncEffects: false
        )
    }

    private func installEventTap() {
        guard eventTap == nil else { return }
        let mask: CGEventMask =
            (1 << CGEventType.rightMouseDown.rawValue)
            | (1 << CGEventType.rightMouseDragged.rawValue)
            | (1 << CGEventType.rightMouseUp.rawValue)
            | (1 << CGEventType.otherMouseDown.rawValue)
            | (1 << CGEventType.otherMouseDragged.rawValue)
            | (1 << CGEventType.otherMouseUp.rawValue)

        let refcon = Unmanaged.passUnretained(self).toOpaque()
        guard let tap = CGEvent.tapCreate(
            tap: .cgSessionEventTap,
            place: .headInsertEventTap,
            options: .defaultTap,
            eventsOfInterest: mask,
            callback: { _, type, event, userInfo -> Unmanaged<CGEvent>? in
                guard let userInfo = userInfo else { return Unmanaged.passUnretained(event) }
                let app = Unmanaged<GlassApp>.fromOpaque(userInfo).takeUnretainedValue()
                return app.handleTapEvent(type: type, event: event)
            },
            userInfo: refcon
        ) else {
            let msg = "CGEvent.tapCreate failed"
            writeAllFD(STDERR_FILENO, "glass: \(msg)\n")
            NSSound.beep()
            let mouse = NSEvent.mouseLocation
            let pt = GlassPoint(x: Double(mouse.x), y: Double(mouse.y))
            stepMachine(
                .showError(message: msg, point: pt, visible: visibleRect(near: pt), prevPID: capturePrevPID()),
                asyncEffects: false
            )
            return
        }

        let src = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, tap, 0)
        CFRunLoopAddSource(CFRunLoopGetMain(), src, .commonModes)
        CGEvent.tapEnable(tap: tap, enable: true)
        self.eventTap = tap
        self.tapRunLoopSource = src
    }

    private func appKitPoint(from cgLoc: CGPoint) -> GlassPoint {
        let primaryH = Double(NSScreen.screens.first?.frame.height ?? 0)
        return GlassPoint(x: Double(cgLoc.x), y: primaryH - Double(cgLoc.y))
    }

    private func visibleRect(near point: GlassPoint) -> GlassRect {
        let nsPt = NSPoint(x: point.x, y: point.y)
        let screen = NSScreen.screens.first { NSMouseInRect(nsPt, $0.frame, false) }
            ?? NSScreen.main
            ?? NSScreen.screens.first
        guard let vis = screen?.visibleFrame else { return fallbackVisibleRect }
        return GlassRect(x: Double(vis.minX), y: Double(vis.minY), width: Double(vis.width), height: Double(vis.height))
    }

    private func capturePrevPID() -> Int32? {
        guard let front = NSWorkspace.shared.frontmostApplication,
              front.processIdentifier != selfPID
        else {
            return nil
        }
        return front.processIdentifier
    }

    private func mouseDownEvent(button: TriggerButton, event: CGEvent) -> GlassEvent {
        let pt = appKitPoint(from: event.location)
        let vis = visibleRect(near: pt)
        if case .idle = machine.state, machine.held == nil {
            reloadConfigIfChanged()
        }
        return .triggerDown(button: button, point: pt, visible: vis, prevPID: capturePrevPID())
    }

    private func handleTapEvent(type: CGEventType, event: CGEvent) -> Unmanaged<CGEvent>? {
        if type == .tapDisabledByTimeout || type == .tapDisabledByUserInput {
            if let tap = eventTap { CGEvent.tapEnable(tap: tap, enable: true) }
            stepMachine(.cancelAll, asyncEffects: true)
            return Unmanaged.passUnretained(event)
        }

        let glassEvent: GlassEvent
        switch type {
        case .rightMouseDown:
            guard event.flags.intersection(triggerModsMask) == .maskAlternate else {
                return Unmanaged.passUnretained(event)
            }
            glassEvent = mouseDownEvent(button: .right, event: event)
        case .otherMouseDown:
            guard event.getIntegerValueField(.mouseEventButtonNumber) == forwardMouseButtonNumber,
                  event.flags.intersection(triggerModsMask).isEmpty
            else {
                return Unmanaged.passUnretained(event)
            }
            glassEvent = mouseDownEvent(button: .forward, event: event)
        case .rightMouseDragged:
            guard machine.held?.button == .right else { return Unmanaged.passUnretained(event) }
            let pt = appKitPoint(from: event.location)
            glassEvent = .triggerDragged(button: .right, point: pt, visible: visibleRect(near: pt))
        case .otherMouseDragged:
            guard machine.held?.button == .forward,
                  event.getIntegerValueField(.mouseEventButtonNumber) == forwardMouseButtonNumber
            else {
                return Unmanaged.passUnretained(event)
            }
            let pt = appKitPoint(from: event.location)
            glassEvent = .triggerDragged(button: .forward, point: pt, visible: visibleRect(near: pt))
        case .rightMouseUp:
            guard machine.held?.button == .right else { return Unmanaged.passUnretained(event) }
            glassEvent = .triggerUp(button: .right, point: appKitPoint(from: event.location))
        case .otherMouseUp:
            guard machine.held?.button == .forward,
                  event.getIntegerValueField(.mouseEventButtonNumber) == forwardMouseButtonNumber
            else {
                return Unmanaged.passUnretained(event)
            }
            glassEvent = .triggerUp(button: .forward, point: appKitPoint(from: event.location))
        default:
            return Unmanaged.passUnretained(event)
        }

        let res = stepMachine(glassEvent, asyncEffects: true)
        return res.swallow ? nil : Unmanaged.passUnretained(event)
    }

    @discardableResult
    private func stepMachine(_ event: GlassEvent, asyncEffects: Bool) -> GlassStepResult {
        let res = machine.step(event)
        if !res.effects.isEmpty {
            let actions = config.actions
            let env = config.env
            if asyncEffects {
                let effects = res.effects
                DispatchQueue.main.async { [weak self] in
                    self?.apply(effects, actions: actions, env: env)
                }
            } else {
                apply(res.effects, actions: actions, env: env)
            }
        }
        return res
    }

    private func reportActionError(title: String, message: String) {
        writeAllFD(STDERR_FILENO, "glass: \(title): \(message)\n")
        DispatchQueue.main.async { [weak self] in
            guard let self = self else { return }
            NSSound.beep()
            let mouse = NSEvent.mouseLocation
            let pt = GlassPoint(x: Double(mouse.x), y: Double(mouse.y))
            self.stepMachine(
                .showError(message: message, point: pt, visible: self.visibleRect(near: pt), prevPID: self.capturePrevPID()),
                asyncEffects: false
            )
        }
    }

    private func apply(_ effects: [GlassEffect], actions: [GlassAction], env: [String: String]) {
        for eff in effects {
            switch eff {
            case .beginRead(let gen, let prevPID):
                guard gen == machine.currentGen else { continue }
                if IsSecureEventInputEnabled() {
                    DispatchQueue.main.async { [weak self] in
                        self?.stepMachine(.inputFinished(gen: gen, input: nil), asyncEffects: false)
                    }
                    continue
                }
                let pid = selfPID
                axQueue.async { [weak self] in
                    guard let self = self else { return }
                    let ax = readFocusedAXSelection(prevPID: prevPID, selfPID: pid)
                    let resolved = resolveInput(ax, snarf: readSnarfText)
                    DispatchQueue.main.async {
                        self.stepMachine(.inputFinished(gen: gen, input: resolved), asyncEffects: false)
                    }
                }

            case .presentStrip(let info):
                guard case .strip(let cur) = machine.state, cur.gen == info.gen else { continue }
                guard let panel = stripPanel, let view = stripView else { continue }
                let targetFrame = NSRect(x: cur.frame.x, y: cur.frame.y, width: cur.frame.width, height: cur.frame.height)
                if panel.frame != targetFrame {
                    panel.setFrame(targetFrame, display: false)
                }
                let displayActions: [GlassAction]
                if case .error = cur.input { displayActions = [] } else { displayActions = actions }
                view.apply(info: cur, actions: displayActions)
                if !panel.isVisible {
                    panel.orderFrontRegardless()
                    NSApp.activate(ignoringOtherApps: true)
                    panel.makeKeyAndOrderFront(nil)
                    panel.makeFirstResponder(view)
                }

            case .hideStrip(let gen, let restorePrevPID):
                guard case .hide(let pidToRestore) = resolveHideStrip(
                    state: machine.state,
                    currentGen: machine.currentGen,
                    effectGen: gen,
                    restorePrevPID: restorePrevPID
                ) else { continue }
                let prev = pidToRestore.flatMap { NSRunningApplication(processIdentifier: $0) }
                hidePanelAndYieldFocus(stripPanel, to: prev)

            case .dispatch(let index, let text, let cwd):
                guard index >= 0, index < actions.count else { continue }
                let action = actions[index]
                do {
                    try dispatchShell(
                        command: action.command,
                        input: Data(text.utf8),
                        maxBytes: glassMaxBytes,
                        envOverrides: env,
                        cwd: cwd
                    ) { [weak self] code, errText in
                        guard code != 0, code != 130 else { return }
                        let msg = firstNonBlankLine(errText) ?? "exit \(code)"
                        self?.reportActionError(title: action.title, message: msg)
                    }
                } catch {
                    reportActionError(title: action.title, message: "\(error)")
                }
            }
        }
    }
}

signal(SIGPIPE, SIG_IGN)
ensureStdioOpen()

private let envHome = ProcessInfo.processInfo.environment["HOME"]
private let homeDir = (envHome?.isEmpty == false) ? envHome! : NSHomeDirectory()
private let envXDG = ProcessInfo.processInfo.environment["XDG_CONFIG_HOME"]?.trimmingCharacters(in: .whitespacesAndNewlines)
private let glassConfigPath: String = {
    if let xdg = envXDG, xdg.hasPrefix("/") {
        return "\(xdg)/glass/actions"
    }
    return "\(homeDir)/.config/glass/actions"
}()

private let basePath = ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin:/usr/sbin:/sbin"
_ = setenv("PATH", "\(homeDir)/.local/bin:\(homeDir)/go/bin:/opt/homebrew/bin:/usr/local/bin:\(basePath)", 1)
_ = chdir(homeDir)

private let initialStamp = fileStamp(glassConfigPath)
private var initialConfig = GlassConfig(env: [:], paletteHotkey: nil, actions: [])
private var initialError: String?
do {
    initialConfig = try readActionsConfigFile(glassConfigPath)
} catch {
    initialError = "\(error)"
    writeAllFD(STDERR_FILENO, "glass: load \(glassConfigPath): \(error)\n")
}

private let app = NSApplication.shared
app.setActivationPolicy(.accessory)
private let delegate = GlassApp(
    configPath: glassConfigPath,
    initialConfig: initialConfig,
    initialStamp: initialStamp,
    initialError: initialError
)
app.delegate = delegate
app.run()
