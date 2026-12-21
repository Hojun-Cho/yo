import Carbon.HIToolbox
import Darwin
import Foundation

struct HotkeySpec: Equatable, Hashable {
    let keyCode: UInt32
    let carbonModifiers: UInt32
    let raw: String

    static func == (lhs: HotkeySpec, rhs: HotkeySpec) -> Bool {
        lhs.keyCode == rhs.keyCode && lhs.carbonModifiers == rhs.carbonModifiers
    }

    func hash(into hasher: inout Hasher) {
        hasher.combine(keyCode)
        hasher.combine(carbonModifiers)
    }
}

struct GlassAction: Equatable {
    let key: Character
    let title: String
    let command: String
}

struct GlassConfig: Equatable {
    let env: [String: String]
    let paletteHotkey: HotkeySpec?
    let actions: [GlassAction]
}

struct ConfigError: Error, CustomStringConvertible, Equatable {
    let message: String
    var description: String { message }
}

struct FileStamp: Equatable {
    let dev: dev_t
    let ino: ino_t
    let mode: mode_t
    let uid: uid_t
    let gid: gid_t
    let mtimeSec: Int
    let mtimeNsec: Int
    let ctimeSec: Int
    let ctimeNsec: Int
    let size: off_t
}

func fileStamp(_ path: String) -> FileStamp? {
    var st = stat()
    guard stat(path, &st) == 0 else { return nil }
    return FileStamp(
        dev: st.st_dev,
        ino: st.st_ino,
        mode: st.st_mode,
        uid: st.st_uid,
        gid: st.st_gid,
        mtimeSec: st.st_mtimespec.tv_sec,
        mtimeNsec: st.st_mtimespec.tv_nsec,
        ctimeSec: st.st_ctimespec.tv_sec,
        ctimeNsec: st.st_ctimespec.tv_nsec,
        size: st.st_size
    )
}

private let carbonModifierTable: [String: UInt32] = [
    "cmd": UInt32(cmdKey),
    "command": UInt32(cmdKey),
    "opt": UInt32(optionKey),
    "option": UInt32(optionKey),
    "alt": UInt32(optionKey),
    "ctrl": UInt32(controlKey),
    "control": UInt32(controlKey),
    "shift": UInt32(shiftKey),
]

private let carbonKeyCodeTable: [String: UInt32] = [
    "a": UInt32(kVK_ANSI_A), "b": UInt32(kVK_ANSI_B), "c": UInt32(kVK_ANSI_C),
    "d": UInt32(kVK_ANSI_D), "e": UInt32(kVK_ANSI_E), "f": UInt32(kVK_ANSI_F),
    "g": UInt32(kVK_ANSI_G), "h": UInt32(kVK_ANSI_H), "i": UInt32(kVK_ANSI_I),
    "j": UInt32(kVK_ANSI_J), "k": UInt32(kVK_ANSI_K), "l": UInt32(kVK_ANSI_L),
    "m": UInt32(kVK_ANSI_M), "n": UInt32(kVK_ANSI_N), "o": UInt32(kVK_ANSI_O),
    "p": UInt32(kVK_ANSI_P), "q": UInt32(kVK_ANSI_Q), "r": UInt32(kVK_ANSI_R),
    "s": UInt32(kVK_ANSI_S), "t": UInt32(kVK_ANSI_T), "u": UInt32(kVK_ANSI_U),
    "v": UInt32(kVK_ANSI_V), "w": UInt32(kVK_ANSI_W), "x": UInt32(kVK_ANSI_X),
    "y": UInt32(kVK_ANSI_Y), "z": UInt32(kVK_ANSI_Z),
    "0": UInt32(kVK_ANSI_0), "1": UInt32(kVK_ANSI_1), "2": UInt32(kVK_ANSI_2),
    "3": UInt32(kVK_ANSI_3), "4": UInt32(kVK_ANSI_4), "5": UInt32(kVK_ANSI_5),
    "6": UInt32(kVK_ANSI_6), "7": UInt32(kVK_ANSI_7), "8": UInt32(kVK_ANSI_8),
    "9": UInt32(kVK_ANSI_9),
    "space": UInt32(kVK_Space),
    "return": UInt32(kVK_Return),
    "enter": UInt32(kVK_Return),
    "tab": UInt32(kVK_Tab),
    "esc": UInt32(kVK_Escape),
    "escape": UInt32(kVK_Escape),
    "f1": UInt32(kVK_F1), "f2": UInt32(kVK_F2), "f3": UInt32(kVK_F3),
    "f4": UInt32(kVK_F4), "f5": UInt32(kVK_F5), "f6": UInt32(kVK_F6),
    "f7": UInt32(kVK_F7), "f8": UInt32(kVK_F8), "f9": UInt32(kVK_F9),
    "f10": UInt32(kVK_F10), "f11": UInt32(kVK_F11), "f12": UInt32(kVK_F12),
    "-": UInt32(kVK_ANSI_Minus),
    "=": UInt32(kVK_ANSI_Equal),
    "[": UInt32(kVK_ANSI_LeftBracket),
    "]": UInt32(kVK_ANSI_RightBracket),
    "\\": UInt32(kVK_ANSI_Backslash),
    ";": UInt32(kVK_ANSI_Semicolon),
    "'": UInt32(kVK_ANSI_Quote),
    ",": UInt32(kVK_ANSI_Comma),
    ".": UInt32(kVK_ANSI_Period),
    "/": UInt32(kVK_ANSI_Slash),
    "`": UInt32(kVK_ANSI_Grave),
]

func mnemonicKeyCode(_ ch: Character) -> UInt16? {
    carbonKeyCodeTable[String(ch)].map(UInt16.init)
}

func parseHotkeySpec(_ raw: String, lineNo: Int = 1) throws -> HotkeySpec {
    guard !raw.isEmpty else {
        throw ConfigError(message: "line \(lineNo): invalid hotkey \"\(raw)\"")
    }
    let parts = raw.split(separator: "+", omittingEmptySubsequences: false)
    guard parts.count >= 2 else {
        throw ConfigError(message: "line \(lineNo): hotkey \"\(raw)\" must include modifier+key")
    }

    var mods: UInt32 = 0
    var keyCode: UInt32?
    for part in parts {
        let tok = String(part).lowercased()
        if tok.isEmpty {
            throw ConfigError(message: "line \(lineNo): empty segment in hotkey \"\(raw)\"")
        }
        if let m = carbonModifierTable[tok] {
            if (mods & m) != 0 {
                throw ConfigError(message: "line \(lineNo): duplicate modifier \"\(tok)\" in hotkey \"\(raw)\"")
            }
            mods |= m
        } else if let k = carbonKeyCodeTable[tok] {
            if keyCode != nil {
                throw ConfigError(message: "line \(lineNo): multiple keys in hotkey \"\(raw)\"")
            }
            keyCode = k
        } else {
            throw ConfigError(message: "line \(lineNo): unknown hotkey token \"\(tok)\"")
        }
    }
    guard mods != 0, let code = keyCode else {
        throw ConfigError(message: "line \(lineNo): hotkey \"\(raw)\" requires at least one modifier and one key")
    }
    return HotkeySpec(keyCode: code, carbonModifiers: mods, raw: raw)
}

private func isValidEnvName(_ name: Substring) -> Bool {
    let scalars = name.unicodeScalars
    guard let first = scalars.first else { return false }
    func isAlpha(_ s: UnicodeScalar) -> Bool {
        (s >= "A" && s <= "Z") || (s >= "a" && s <= "z") || s == "_"
    }
    func isDigit(_ s: UnicodeScalar) -> Bool {
        s >= "0" && s <= "9"
    }
    return isAlpha(first) && scalars.dropFirst().allSatisfy { isAlpha($0) || isDigit($0) }
}

private func parseMnemonic(_ raw: Substring, lineNo: Int) throws -> Character {
    let scalars = raw.unicodeScalars
    guard scalars.count == 1, let s = scalars.first else {
        throw ConfigError(message: "line \(lineNo): key must be a single ASCII letter or digit")
    }
    if s >= "A" && s <= "Z" { return Character(UnicodeScalar(s.value + 32)!) }
    if (s >= "a" && s <= "z") || (s >= "0" && s <= "9") { return Character(s) }
    throw ConfigError(message: "line \(lineNo): invalid key \"\(raw)\"")
}

private func nextToken(_ s: Substring) -> (token: Substring, rest: Substring) {
    let trimmed = trimSpaceTab(s)
    let scalars = trimmed.unicodeScalars
    let end = scalars.firstIndex(where: { $0 == " " || $0 == "\t" }) ?? scalars.endIndex
    return (trimmed[..<end], trimSpaceTab(trimmed[end...]))
}

func parseActionsConfig(_ text: String) throws -> GlassConfig {
    let rawLines = text.unicodeScalars.split(separator: "\n", omittingEmptySubsequences: false)
    var envMap: [String: String] = [:]
    var paletteHotkey: HotkeySpec?
    var actions: [GlassAction] = []
    var seenKeys: Set<Character> = []
    var seenTitles: Set<String> = []

    for (idx, rawLine) in rawLines.enumerated() {
        let lineNo = idx + 1
        let stripped = rawLine.last == "\r" ? rawLine.dropLast() : rawLine
        let line = trimSpaceTab(Substring(stripped))
        if line.isEmpty || line.unicodeScalars.first == "#" {
            continue
        }

        let (first, rest1) = nextToken(line)
        if first == "palette" {
            if paletteHotkey != nil {
                throw ConfigError(message: "line \(lineNo): duplicate palette directive")
            }
            let (hkTok, extra) = nextToken(rest1)
            guard !hkTok.isEmpty && extra.isEmpty else {
                throw ConfigError(message: "line \(lineNo): palette expects a single hotkey")
            }
            paletteHotkey = try parseHotkeySpec(String(hkTok), lineNo: lineNo)
            continue
        }

        if let eq = first.firstIndex(of: "=") {
            let name = first[..<eq]
            guard isValidEnvName(name) else {
                throw ConfigError(message: "line \(lineNo): invalid env variable \"\(name)\"")
            }
            let valStart = line.index(after: eq)
            let val = String(trimSpaceTab(line[valStart...]))
            guard !val.isEmpty else {
                throw ConfigError(message: "line \(lineNo): env \(name) requires a value")
            }
            let keyStr = String(name)
            if envMap[keyStr] != nil {
                throw ConfigError(message: "line \(lineNo): duplicate env variable \"\(keyStr)\"")
            }
            envMap[keyStr] = val
            continue
        }

        let key = try parseMnemonic(first, lineNo: lineNo)
        let (titleSub, cmdSub) = nextToken(rest1)
        guard !titleSub.isEmpty, !cmdSub.isEmpty else {
            throw ConfigError(message: "line \(lineNo): expected <key> <title> <command>")
        }
        let title = String(titleSub)
        guard seenKeys.insert(key).inserted else {
            throw ConfigError(message: "line \(lineNo): duplicate action key \"\(key)\"")
        }
        guard seenTitles.insert(title).inserted else {
            throw ConfigError(message: "line \(lineNo): duplicate action title \"\(title)\"")
        }
        actions.append(GlassAction(key: key, title: title, command: String(cmdSub)))
    }

    guard !actions.isEmpty else {
        throw ConfigError(message: "actions config contains no entries")
    }
    return GlassConfig(env: envMap, paletteHotkey: paletteHotkey, actions: actions)
}

func readActionsConfigFile(_ path: String, maxBytes: Int = 1 << 20) throws -> GlassConfig {
    var st = stat()
    if stat(path, &st) != 0 {
        throw ConfigError(message: "\(PosixError(op: "stat \(path)", code: errno))")
    }
    guard (st.st_mode & S_IFMT) == S_IFREG else {
        throw ConfigError(message: "\(path): not a regular file")
    }
    guard st.st_size <= off_t(maxBytes) else {
        throw ConfigError(message: "\(path): exceeds \(maxBytes) byte limit")
    }
    let text: String
    do {
        text = try String(contentsOfFile: path, encoding: .utf8)
    } catch {
        throw ConfigError(message: "read \(path): \(error.localizedDescription)")
    }
    return try parseActionsConfig(text)
}
