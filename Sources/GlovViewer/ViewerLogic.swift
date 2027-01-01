import Carbon
import CoreGraphics
import Foundation
import GlovCore
import GlovDaemonAPI

/// Tells the terminal how to end the viewer. The window opens in front, so a Ctrl+C meant for the terminal easily goes to the guest.
func viewerHint(vm: String, host: String?, readOnly: Bool) -> String {
    let name = vm + (host.map { " @ " + $0 } ?? "")
    return "Viewing \(name). To end, close the window or press Ctrl+C here\(readOnly ? "" : "; keys pressed in the window go to the VM")."
}

/// Input belongs to the frame the user saw; a disconnect or replacement connection invalidates queued events.
struct ViewerInputState {
    struct Ticket: Equatable, Sendable {
        let generation: Int
        let connectionID: String?
        /// A Windows glovd's name for its connection to the screen (`Results.Screenshot`).
        var screen: String?
        /// The size of the frame that coordinates are of.
        var size = CGSize.zero

        /// What tells such a glovd which picture the input was made on.
        var seen: Params.Seen? { screen.map { Params.Seen(width: Int(size.width), height: Int(size.height), connectionID: $0) } }
    }
    private var generation = 0
    private var connected = false
    private var latest = Ticket(generation: 0, connectionID: nil)
    var ticket: Ticket? {
        connected ? Ticket(generation: generation, connectionID: latest.connectionID, screen: latest.screen, size: latest.size) : nil
    }

    mutating func frameReceived(connectionID: String?, screen: String? = nil, size: CGSize = .zero) {
        if connected && (latest.connectionID != connectionID || latest.screen != screen) { generation += 1 }
        latest = Ticket(generation: generation, connectionID: connectionID, screen: screen, size: size)
        connected = true
    }

    mutating func disconnected() { connected = false; generation += 1 }
    /// Takes input made on a frame of another size too: it names that.
    func accepts(_ ticket: Ticket) -> Bool { connected && ticket.generation == generation }
}

/// Where the frame sits inside a view of `viewSize`, scaled to fit and centred (letterboxed).
func fittedRect(frame: CGSize, in viewSize: CGSize) -> CGRect {
    guard frame.width > 0, frame.height > 0, viewSize.width > 0, viewSize.height > 0 else { return .zero }
    let scale = min(viewSize.width / frame.width, viewSize.height / frame.height)
    let size = CGSize(width: frame.width * scale, height: frame.height * scale)
    return CGRect(x: (viewSize.width - size.width) / 2, y: (viewSize.height - size.height) / 2, width: size.width, height: size.height)
}

/// A point in a bottom-left-origin view to screenshot pixels (top-left origin), in the daemon's input coordinates.
/// Outside the picture it returns nil, or with `clamping` the nearest edge pixel.
func guestPoint(_ p: CGPoint, viewSize: CGSize, frame: CGSize, clamping: Bool = false) -> (x: Int, y: Int)? {
    let r = fittedRect(frame: frame, in: viewSize)
    guard r.width > 0, r.height > 0 else { return nil }
    if !clamping && !r.contains(p) { return nil }
    let fx = min(1, max(0, (p.x - r.minX) / r.width))
    let fy = min(1, max(0, (r.maxY - p.y) / r.height))
    return (min(Int(frame.width) - 1, Int(fx * frame.width)), min(Int(frame.height) - 1, Int(fy * frame.height)))
}

/// Whether the guest's own pointer is part of its frames, so that the Mac's can be hidden over them; nil while the guest
/// has not told its OS. Known only for a Windows guest on this Mac's QEMU, whose display drivers draw the pointer into
/// the picture (viogpudo without its HWCursor setting, and ramfb).
func framesShowPointer(engine: String?, guestOS: String?, remote: Bool) -> Bool? {
    guard !remote, engine == "qemu" else { return false }
    return guestOS.map { $0 == "windows" }
}

/// The PNG of a pointer fit to be the Mac's: a daemon, maybe on another host, must not cover the screen with one, or have
/// it point elsewhere than where it shows. No guest's pointer on virtio-gpu is over 64 pixels.
func pointerImage(_ shape: Results.Screenshot.Pointer) -> Data? {
    guard let data = Data(base64Encoded: shape.png), let size = Relay.pictureSize(data), size.width <= 64, size.height <= 64,
        (0..<size.width).contains(shape.hotX), (0..<size.height).contains(shape.hotY)
    else { return nil }
    return data
}

/// What the Mac's pointer looks like over the picture.
enum PointerLook: Equatable {
    case arrow
    /// The guest's own pointer, in the picture, follows it.
    case hidden
    /// The guest's shape, which its frames lack.
    case shape(Results.Screenshot.Pointer)
}

/// `shape` is what the last frame came with. Without one the guest's pointer may be in the picture (`framesShowPointer`),
/// where it stands still while a button is held: that is sent on release.
func pointerLook(shape: Results.Screenshot.Pointer?, framesShowPointer: Bool, takesInput: Bool, pressed: Bool) -> PointerLook {
    guard takesInput else { return .arrow }
    if let shape { return .shape(shape) }
    return framesShowPointer && !pressed ? .hidden : .arrow
}

/// Input on its way to the daemon. While some is being delivered only the latest pointer move is kept, and it is sent
/// before whatever input follows it, so the guest's pointer always ends up where the Mac's is.
struct InputBacklog<Op> {
    private var queued = 0
    private var move: Op?

    /// Takes new input; returns what to queue now, in order.
    mutating func add(_ op: Op, isMove: Bool) -> [Op] {
        if isMove, queued > 0 {
            move = op
            return []
        }
        let ready = [isMove ? nil : move, op].compactMap { $0 }
        move = nil
        queued += ready.count
        return ready
    }

    /// Records that one queued input was delivered or dropped; returns the move to queue now, if one waited.
    mutating func finished() -> Op? {
        queued -= 1
        guard queued == 0, let next = move else { return nil }
        move = nil
        queued = 1
        return next
    }
}

/// Turns of the wheel too small for a tick, until they make one. Positive is down and right.
struct WheelTurn {
    private var x = 0.0, y = 0.0

    /// Adds a turn; returns the whole ticks there are now.
    mutating func add(dx: Double, dy: Double) -> (dx: Int, dy: Int) {
        (Self.ticks(&x, dx), Self.ticks(&y, dy))
    }

    private static func ticks(_ have: inout Double, _ by: Double) -> Int {
        if by == 0 { return 0 }
        have = have * by < 0 ? by : have + by  // the other way: at once, not after what was left
        let whole = have.rounded(.towardZero)
        have -= whole
        return Int(whole)
    }
}

/// Which screen size to ask a resizable guest for, from the view's size in points: one request per size, and the same
/// size again once a request failed (a guest still booting, or no one signed in yet), after a growing wait. Sizes are
/// guest screens (`PixelSize.screen(fitting:)`), as the full-screen mode glovd gives the guest is
/// (`HostScreen.fullScreenSize`), so full screen asks for exactly that mode.
struct DisplayFitter {
    private var last: (width: Int, height: Int)?
    private var failures = 0

    mutating func request(for view: CGSize) -> (width: Int, height: Int)? {
        guard let size = PixelSize.screen(fitting: Int(view.width.rounded(.down)), Int(view.height.rounded(.down))) else { return nil }
        let wanted = (width: size.width, height: size.height)
        if let last, last == wanted { return nil }
        last = wanted
        return wanted
    }

    /// Records a failed request; returns how long to wait before asking again (2 s, doubling up to 30 s) and whether it
    /// is the first failure in a row, the one worth reporting.
    mutating func failed() -> (retryAfter: Duration, first: Bool) {
        last = nil
        failures += 1
        return (.seconds(min(30, 2 << min(failures - 1, 4))), failures == 1)
    }
    mutating func succeeded() { failures = 0 }
    mutating func reset() { last = nil; failures = 0 }
}

/// Decides when to ask the daemon for the next frame: never while a request is in flight or the window is hidden.
struct FramePacer {
    var inFlight = false
    var paused = false
    /// Polling interval; 100 ms is 10 fps at best.
    var interval: Duration = .milliseconds(100)
    /// Interval while the daemon or VM is unavailable, so a stopped VM is not hammered.
    var errorInterval: Duration = .seconds(1)
    var failing = false

    var shouldPoll: Bool { !inFlight && !paused }
    var nextDelay: Duration { failing ? errorInterval : interval }
}

enum KeyAction: Equatable {
    /// `input.type`: printable text.
    case type(String)
    /// `input.key`: a combo such as `ctrl+alt+delete` or `enter`.
    case key(String)
}

struct KeyModifiers: OptionSet {
    let rawValue: Int
    static let shift = KeyModifiers(rawValue: 1)
    static let control = KeyModifiers(rawValue: 2)
    static let option = KeyModifiers(rawValue: 4)
    static let command = KeyModifiers(rawValue: 8)
}

enum KeyMapper {
    /// macOS virtual key codes of the non-printing keys, to the daemon's key names.
    static let special: [UInt16: String] = [
        36: "enter", 76: "enter", 48: "tab", 49: "space", 51: "backspace", 117: "delete", 53: "esc",
        114: "insert", 115: "home", 119: "end", 116: "pageup", 121: "pagedown",
        123: "left", 124: "right", 125: "down", 126: "up",
        122: "f1", 120: "f2", 99: "f3", 118: "f4", 96: "f5", 97: "f6", 98: "f7", 100: "f8", 101: "f9", 109: "f10", 103: "f11", 111: "f12",
    ]

    static func isPrintableASCII(_ s: String) -> Bool { !s.isEmpty && s.utf8.allSatisfy { $0 >= 0x20 && $0 < 0x7f } }

    /// `characters` of a key press, or, when the daemon cannot type those, what the key types on the Mac's Latin layout.
    /// Under an input method such as Cangjie each key has a character of that method ("日" for A); the guest's own input
    /// method wants the key.
    @MainActor static func typeable(_ characters: String?, keyCode: UInt16, shift: Bool = false, capsLock: Bool = false) -> String? {
        if let characters, isPrintableASCII(characters) { return characters }
        return latin(keyCode: keyCode, shift: shift, capsLock: capsLock)
    }

    @MainActor private static func latin(keyCode: UInt16, shift: Bool, capsLock: Bool) -> String? {
        guard let source = TISCopyCurrentASCIICapableKeyboardLayoutInputSource()?.takeRetainedValue(),
            let property = TISGetInputSourceProperty(source, kTISPropertyUnicodeKeyLayoutData)
        else { return nil }
        let layout = Unmanaged<CFData>.fromOpaque(property).takeUnretainedValue() as Data
        let modifiers = UInt32((shift ? shiftKey : 0) | (capsLock ? alphaLock : 0)) >> 8
        var dead: UInt32 = 0, length = 0, characters = [UniChar](repeating: 0, count: 4)
        let status = layout.withUnsafeBytes {
            UCKeyTranslate(
                $0.bindMemory(to: UCKeyboardLayout.self).baseAddress, keyCode, UInt16(kUCKeyActionDown), modifiers, UInt32(LMGetKbdType()),
                OptionBits(kUCKeyTranslateNoDeadKeysMask), &dead, characters.count, &length, &characters)
        }
        return status == noErr ? String(utf16CodeUnits: characters, count: length) : nil
    }

    /// What to send for a key press, or nil when the daemon cannot express it (Command shortcuts, non-ASCII, bare modifiers).
    /// `unmodified` is the key's character ignoring Control and Option, so Option+F is "f", not "ƒ".
    static func action(keyCode: UInt16, characters: String?, unmodified: String?, modifiers: KeyModifiers) -> KeyAction? {
        if modifiers.contains(.command) { return nil }
        var parts: [String] = []
        if modifiers.contains(.control) { parts.append("ctrl") }
        if modifiers.contains(.option) { parts.append("alt") }
        if modifiers.contains(.shift) { parts.append("shift") }
        if let name = special[keyCode] { return .key((parts + [name]).joined(separator: "+")) }
        if modifiers.contains(.control) || modifiers.contains(.option) {
            guard let u = unmodified?.lowercased(), u.count == 1, isPrintableASCII(u) else { return nil }
            return .key((parts + [u]).joined(separator: "+"))
        }
        guard let c = characters, isPrintableASCII(c) else { return nil }
        return .type(c)
    }
}

/// A message for the window when a daemon call fails, whether it means input is refused rather than the VM or daemon being
/// away, and whether the input was only for a picture that is gone, which the next frame puts right.
func describeFailure(_ error: Error) -> (text: String, inputRefused: Bool, stale: Bool) {
    let text = "\(error)"
    let stale = if case RemoteDaemonError.staleInput = error { true } else { (error as? RPCError)?.code == RPCError.staleInput }
    return (text, text.contains("agent control is disabled"), stale)
}
