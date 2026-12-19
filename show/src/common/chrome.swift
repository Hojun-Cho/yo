import AppKit

func dynamicHexColor(light: UInt32, dark: UInt32) -> NSColor {
    NSColor(name: nil) { appearance in
        let hex = (appearance.bestMatch(from: [.darkAqua, .aqua]) == .darkAqua) ? dark : light
        return NSColor(
            srgbRed: CGFloat((hex >> 16) & 0xFF) / 255.0,
            green: CGFloat((hex >> 8) & 0xFF) / 255.0,
            blue: CGFloat(hex & 0xFF) / 255.0,
            alpha: 1.0
        )
    }
}

let singleLineParagraphStyle: NSParagraphStyle = {
    let ps = NSMutableParagraphStyle()
    ps.lineBreakMode = .byTruncatingTail
    ps.allowsDefaultTighteningForTruncation = false
    return ps.copy() as! NSParagraphStyle
}()

func centeredLineRect(x: CGFloat, bandY: CGFloat, width: CGFloat, bandH: CGFloat, font: NSFont) -> NSRect {
    let lineH = ceil(font.ascender - font.descender + font.leading)
    let y = bandY + floor((bandH - lineH) / 2.0)
    return NSRect(x: x, y: y, width: max(0, width), height: lineH)
}

func hidePanelAndYieldFocus(_ panel: NSPanel?, to prev: NSRunningApplication?) {
    let shouldRestore = NSApp.isActive
    panel?.orderOut(nil)
    if shouldRestore, let prev = prev, !prev.isTerminated, prev != .current {
        NSApp.yieldActivation(to: prev)
        prev.activate()
    }
}
