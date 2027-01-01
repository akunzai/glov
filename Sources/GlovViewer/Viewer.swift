import AppKit
import Foundation
import GlovCore
import GlovDaemonAPI
import ImageIO

/// Opens the viewer window for `vm` and runs the AppKit event loop until the app terminates (window closed or Quit).
///
/// Call it on the process's main thread, outside any Swift concurrency job: `NSApplication.run()` nested in a main-queue
/// job starves the main actor's other jobs (the viewer's frame loops), and Swift's own main run loop stops on its own.
public func runViewer(vm: String, client: DaemonClient, logFps: Bool, readOnly: Bool) {
    MainActor.assumeIsolated {
        let app = NSApplication.shared
        app.setActivationPolicy(.regular)
        app.applicationIconImage = AppIcon.image(.plain)
        let controller = ViewerController(vm: vm, client: client, logFps: logFps, readOnly: readOnly)
        app.delegate = controller
        app.run()
    }
}

struct Frame: @unchecked Sendable {
    let image: CGImage
    /// Size of the whole screen in screenshot pixels; input coordinates are relative to it.
    let size: CGSize
    let connectionID: String?
    /// A Windows glovd's connection to the screen.
    let screen: String?
    /// The guest's pointer shape, when `image` lacks the pointer.
    let pointer: Results.Screenshot.Pointer?
    let payloadBytes: Int
    let roundTrip: Duration
}

/// Fetches and decodes one frame off the main thread. `separatePointer` asks for the guest's pointer apart from it.
func fetchFrame(vm: String, client: DaemonClient, separatePointer: Bool) async throws -> Frame {
    let started = ContinuousClock.now
    // The guest's own pixels: the window scales them, and a full-screen guest is wider than the daemon's 1280 default.
    let reply = try await client.callWithConnectionID(Method.screenshot, try JSONValue(encoding: Params.Screenshot(vm: vm, maxWidth: Relay.maxSide, separatePointer: separatePointer ? true : nil)),
        relayed: ["aside": true])  // a Windows glovd then keeps an agent's coordinates those of its own screenshot
    let shot = try reply.result.decode(Results.Screenshot.self)
    guard (1...Relay.maxSide).contains(shot.frameWidth), (1...Relay.maxSide).contains(shot.frameHeight) else {
        throw DaemonClientError.badReply("a screen of \(shot.frameWidth)x\(shot.frameHeight)")
    }
    guard let data = Data(base64Encoded: shot.png), Relay.isPicture(data), let src = CGImageSourceCreateWithData(data as CFData, nil),
        let image = CGImageSourceCreateImageAtIndex(src, 0, nil)
    else { throw DaemonClientError.badReply("screenshot is not a PNG") }
    return Frame(image: image, size: CGSize(width: shot.frameWidth, height: shot.frameHeight), connectionID: reply.connectionID,
                 screen: shot.connectionID, pointer: shot.pointer, payloadBytes: shot.png.utf8.count, roundTrip: ContinuousClock.now - started)
}

enum InputOp: Sendable {
    case move(Int, Int)
    case click(x: Int, y: Int, button: String, count: Int)
    case drag(from: (Int, Int), to: (Int, Int))
    case scroll(x: Int, y: Int, dx: Int, dy: Int)
    case action(KeyAction)
    case keyCombo(String)
}

@MainActor
final class ScreenView: NSView {
    var frameSize = CGSize.zero
    /// Called with an operation to forward; the controller decides whether input is allowed.
    var send: (InputOp) -> Void = { _ in }
    var inputTicket: () -> ViewerInputState.Ticket? = { nil }
    /// The guest's pointer is in the frames, so the Mac's would be a second one.
    var framesShowPointer = false
    private var dragStart: (point: (Int, Int), ticket: ViewerInputState.Ticket)? { didSet { updatePointer() } }
    /// The guest's pointer shape, when the frames lack the pointer: the Mac's takes it.
    var pointerShape: Results.Screenshot.Pointer?
    /// What the Mac's pointer looks like now, and where in the view.
    private var look = PointerLook.arrow
    private var lookRect = CGRect.zero
    private var cursor = NSCursor.arrow
    private static let noPointer = NSCursor(image: NSImage(size: NSSize(width: 16, height: 16), flipped: false) { _ in true }, hotSpot: .zero)
    private var downButton = "left"
    private var clicked: (Int, Int)?
    /// Where the button went down, which `dragStart` need not be.
    private var pressed = (0, 0)
    private var wheel = WheelTurn()

    override var acceptsFirstResponder: Bool { true }
    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
    override var wantsUpdateLayer: Bool { true }

    override init(frame: NSRect) {
        super.init(frame: frame)
        wantsLayer = true
        layer?.contentsGravity = .resizeAspect
        layer?.backgroundColor = NSColor.black.cgColor
        addTrackingArea(NSTrackingArea(rect: .zero, options: [.mouseMoved, .activeInKeyWindow, .inVisibleRect], owner: self))
    }
    required init?(coder: NSCoder) { fatalError() }

    private func point(_ e: NSEvent, clamping: Bool = false) -> (x: Int, y: Int)? {
        guestPoint(convert(e.locationInWindow, from: nil), viewSize: bounds.size, frame: frameSize, clamping: clamping)
    }

    /// Whether the Mac's pointer leads the guest's now: elsewhere the guest's own is to be seen, as when an agent moves it.
    var leadsPointer: Bool {
        guard inputTicket() != nil, let window, window.isKeyWindow else { return false }
        return fittedRect(frame: frameSize, in: bounds.size).contains(convert(window.mouseLocationOutsideOfEventStream, from: nil))
    }

    /// Takes over what the pointer is to look like now; false when nothing changed.
    private func refreshLook() -> Bool {
        let newLook = pointerLook(shape: pointerShape, framesShowPointer: framesShowPointer, takesInput: inputTicket() != nil, pressed: dragStart != nil)
        let newRect = newLook == .arrow ? .zero : fittedRect(frame: frameSize, in: bounds.size)
        guard newLook != look || newRect != lookRect else { return false }
        (look, lookRect) = (newLook, newRect)
        cursor = switch newLook {
        case .arrow: .arrow
        case .hidden: Self.noPointer
        case .shape(let shape): Self.cursor(shape, scale: newRect.width / max(1, frameSize.width)) ?? .arrow
        }
        return true
    }

    /// `shape` as a pointer for a picture drawn at `scale` points per guest pixel.
    private static func cursor(_ shape: Results.Screenshot.Pointer, scale: CGFloat) -> NSCursor? {
        guard scale > 0, let data = pointerImage(shape), let bitmap = NSBitmapImageRep(data: data) else { return nil }
        let scale = min(scale, 4)  // a daemon that claims a tiny frame must not get a pointer that covers the screen
        let image = NSImage(size: NSSize(width: CGFloat(bitmap.pixelsWide) * scale, height: CGFloat(bitmap.pixelsHigh) * scale))
        bitmap.size = image.size
        image.addRepresentation(bitmap)
        return NSCursor(image: image, hotSpot: NSPoint(x: CGFloat(shape.hotX) * scale, y: CGFloat(shape.hotY) * scale))
    }

    // AppKit applies cursor rects only in the key window, the one whose pointer moves are forwarded.
    override func resetCursorRects() {
        _ = refreshLook()
        if !lookRect.isEmpty { addCursorRect(lookRect, cursor: cursor) }
    }

    /// Changes the Mac's pointer after a change that may decide it; cheap when nothing did.
    func updatePointer() {
        let wasArrow = look == .arrow
        guard let window, refreshLook() else { return }
        window.invalidateCursorRects(for: self)
        // Cursor rects take effect as the pointer moves; one at rest is changed here.
        let at = convert(window.mouseLocationOutsideOfEventStream, from: nil)
        guard window.isKeyWindow, bounds.contains(at) else { return }
        guard lookRect.contains(at) else { NSCursor.arrow.set(); return }
        cursor.set()
        if wasArrow, let p = guestPoint(at, viewSize: bounds.size, frame: frameSize) { send(.move(p.x, p.y)) }
    }

    override func mouseMoved(with e: NSEvent) { if let p = point(e) { send(.move(p.x, p.y)) } }
    override func mouseDown(with e: NSEvent) { begin(e, "left") }
    override func rightMouseDown(with e: NSEvent) { begin(e, "right") }
    override func otherMouseDown(with e: NSEvent) { begin(e, "middle") }
    override func mouseUp(with e: NSEvent) { end(e) }
    override func rightMouseUp(with e: NSEvent) { end(e) }
    override func otherMouseUp(with e: NSEvent) { end(e) }

    private func begin(_ e: NSEvent, _ button: String) {
        window?.makeFirstResponder(self)
        guard let p = point(e), let ticket = inputTicket() else { dragStart = nil; return }
        // The guest pairs two clicks itself: the second is another single one, at the very place of the first.
        var at = (p.x, p.y)
        if e.clickCount > 1, let c = clicked, abs(c.0 - at.0) + abs(c.1 - at.1) < 16 { at = c }
        pressed = (p.x, p.y)
        dragStart = (at, ticket)
        downButton = button
    }

    /// A press and release close together is a click; otherwise it is a drag from where it began to where it ended.
    private func end(_ e: NSEvent) {
        guard let start = dragStart, start.ticket == inputTicket(), let p = point(e, clamping: true) else { dragStart = nil; return }
        let s = start.point
        if abs(p.x - pressed.0) + abs(p.y - pressed.1) < 4 {
            clicked = s
            send(.click(x: s.0, y: s.1, button: downButton, count: 1))
        } else {
            send(.drag(from: s, to: (p.x, p.y)))
        }
        dragStart = nil  // after the input above: hiding the pointer again sends a move
    }

    override func scrollWheel(with e: NSEvent) {
        guard let p = point(e) else { return }
        // The daemon takes wheel ticks, positive down; macOS deltas are positive up. Trackpads report points, so scale them.
        let k: CGFloat = e.hasPreciseScrollingDeltas ? 1.0 / 10 : 1
        let (dx, dy) = wheel.add(dx: -e.scrollingDeltaX * k, dy: -e.scrollingDeltaY * k)
        if dx != 0 || dy != 0 { send(.scroll(x: p.x, y: p.y, dx: dx, dy: dy)) }
    }

    override func keyDown(with e: NSEvent) {
        var m: KeyModifiers = []
        let f = e.modifierFlags
        if f.contains(.shift) { m.insert(.shift) }
        if f.contains(.control) { m.insert(.control) }
        if f.contains(.option) { m.insert(.option) }
        if f.contains(.command) { m.insert(.command) }
        let characters = KeyMapper.typeable(e.characters, keyCode: e.keyCode, shift: f.contains(.shift), capsLock: f.contains(.capsLock))
        let unmodified = KeyMapper.typeable(e.charactersIgnoringModifiers, keyCode: e.keyCode)
        if let a = KeyMapper.action(keyCode: e.keyCode, characters: characters, unmodified: unmodified, modifiers: m) { send(.action(a)) }
    }
    // Keys the system would otherwise beep for or treat as shortcuts.
    override func performKeyEquivalent(with e: NSEvent) -> Bool { false }
}

@MainActor
final class ViewerController: NSObject, NSApplicationDelegate, NSWindowDelegate {
    let vm: String
    let client: DaemonClient
    let logFps: Bool
    var readOnly: Bool
    var inputRefused = false
    var pacer = FramePacer()
    let window: NSWindow
    let screen = ScreenView(frame: NSRect(x: 0, y: 0, width: 960, height: 600))
    let banner = NSTextField(labelWithString: "")
    var readOnlyItem: NSMenuItem?
    var frames = 0
    var lastLog = ContinuousClock.now
    var backlog = InputBacklog<(ViewerInputState.Ticket, InputOp)>()
    var inputState = ViewerInputState()
    var payloadBytes = 0
    var frameTime = Duration.zero
    var inputTime = Duration.zero
    var inputCount = 0
    /// The guest's screen follows the window (virtio-gpu, and not read-only); otherwise the window keeps the guest's aspect ratio.
    var fitsGuest = false
    var fitter = DisplayFitter()
    var fitTask: Task<Void, Never>?
    var pointerTask: Task<Void, Never>?
    let ops: AsyncStream<(ViewerInputState.Ticket, InputOp)>
    let opsIn: AsyncStream<(ViewerInputState.Ticket, InputOp)>.Continuation

    init(vm: String, client: DaemonClient, logFps: Bool, readOnly: Bool) {
        self.vm = vm; self.client = client; self.logFps = logFps; self.readOnly = readOnly
        (ops, opsIn) = AsyncStream.makeStream()
        window = NSWindow(
            contentRect: screen.frame, styleMask: [.titled, .closable, .miniaturizable, .resizable], backing: .buffered, defer: false)
        window.collectionBehavior.insert(.fullScreenPrimary)
        super.init()
    }

    func applicationDidFinishLaunching(_ n: Notification) {
        window.title = "\(vm)\(client.remoteHost.map { " @ " + $0 } ?? "") - glov"
        window.contentView = screen
        window.delegate = self
        window.isReleasedWhenClosed = false
        window.center()
        banner.textColor = .white
        banner.backgroundColor = NSColor.black.withAlphaComponent(0.75)
        banner.drawsBackground = true
        banner.alignment = .center
        banner.translatesAutoresizingMaskIntoConstraints = false
        banner.isHidden = true
        screen.addSubview(banner)
        NSLayoutConstraint.activate([
            banner.leadingAnchor.constraint(equalTo: screen.leadingAnchor), banner.trailingAnchor.constraint(equalTo: screen.trailingAnchor),
            banner.topAnchor.constraint(equalTo: screen.topAnchor),
        ])
        screen.send = { [weak self] op in self?.forward(op) }
        screen.inputTicket = { [weak self] in
            guard let self, !self.readOnly, !self.inputRefused else { return nil }
            return self.inputState.ticket
        }
        installMenu()
        let nc = NotificationCenter.default
        for name in [NSWindow.didMiniaturizeNotification, NSWindow.didDeminiaturizeNotification, NSWindow.didChangeOcclusionStateNotification] {
            nc.addObserver(forName: name, object: window, queue: .main) { [weak self] _ in MainActor.assumeIsolated { self?.updatePaused() } }
        }
        window.makeKeyAndOrderFront(nil)
        // `glov view` runs as a child of the terminal, which never yields activation, so the cooperative
        // `activate()` is ignored and the window opens behind it; only the deprecated forced form brings it forward.
        NSApplication.shared.activate(ignoringOtherApps: true)
        window.makeFirstResponder(screen)
        FileHandle.standardError.write(Data((viewerHint(vm: vm, host: client.remoteHost, readOnly: readOnly) + "\n").utf8))
        refreshBanner()
        Task { await sendLoop() }
        Task { await pollLoop() }
        Task { await badgeIcon() }
    }

    /// Replaces the plain Dock icon with the badge for the VM's guest OS, so two viewers are told apart at a glance.
    func badgeIcon() async {
        guard let info = try? await client.call(Method.vmStatus, Params.VM(vm: vm), as: Results.VMInfo.self) else { return }
        let variant = AppIcon.variant(engine: info.engine, os: info.os)
        if variant != .plain, let image = AppIcon.image(variant) { NSApplication.shared.applicationIconImage = image }
    }

    /// Decides, on each new connection, whether the guest's screen follows the window: the VM may have been started,
    /// or restarted onto virtio-gpu, since the viewer opened.
    func updateFitting() async {
        guard let info = try? await client.call(Method.vmStatus, Params.VM(vm: vm), as: Results.VMInfo.self) else { return }
        fitsGuest = info.screenFits == true && !readOnly
        if fitsGuest {
            window.contentAspectRatio = .zero
            window.contentResizeIncrements = NSSize(width: 1, height: 1)
        }
        fitter.reset()
        scheduleFit()
    }

    /// Finds out, on each new connection, whether the frames show the guest's pointer, asking again until its Guest
    /// Service tells its OS; until then the Mac's pointer stays.
    func watchPointer() {
        pointerTask?.cancel()
        screen.framesShowPointer = false
        let remote = client.remoteHost != nil
        pointerTask = Task { [weak self, client, vm] in
            while !Task.isCancelled {
                let info = try? await client.call(Method.vmStatus, Params.VM(vm: vm), as: Results.VMInfo.self)
                guard !Task.isCancelled else { return }
                if let info, let shows = framesShowPointer(engine: info.engine, guestOS: info.agent?.os, remote: remote) {
                    self?.screen.framesShowPointer = shows
                    self?.screen.updatePointer()
                    return
                }
                try? await Task.sleep(for: .seconds(3))
            }
        }
    }

    // MARK: Guest screen size

    func windowDidResize(_ n: Notification) { scheduleFit() }
    func windowDidEnterFullScreen(_ n: Notification) { scheduleFit() }
    func windowDidExitFullScreen(_ n: Notification) { scheduleFit() }

    /// Asks the guest for the window's size once it has stopped changing (a live resize sends many).
    func scheduleFit(after delay: Duration = .milliseconds(400)) {
        fitTask?.cancel()
        guard fitsGuest, !readOnly else { return }
        fitTask = Task { [weak self] in
            try? await Task.sleep(for: delay)
            guard !Task.isCancelled, let self else { return }
            await self.fit()
        }
    }

    func fit() async {
        let size = screen.bounds.size
        guard !readOnly, let wanted = fitter.request(for: size) else { return }
        do {
            _ = try await client.call(Method.screenFit, Params.ScreenFit(vm: vm, width: wanted.width, height: wanted.height), as: Results.ScreenFit.self)
            fitter.succeeded()
        } catch {
            let (retryAfter, first) = fitter.failed()
            if first {
                FileHandle.standardError.write(Data("viewer: cannot fit the guest's screen to \(wanted.width)x\(wanted.height), retrying: \(error)\n".utf8))
            }
            scheduleFit(after: retryAfter)
        }
    }

    // Closing the window ends the viewer; the VM belongs to glovd and is untouched.
    func applicationShouldTerminateAfterLastWindowClosed(_ app: NSApplication) -> Bool { true }

    func updatePaused() {
        pacer.paused = window.isMiniaturized || !window.occlusionState.contains(.visible)
    }

    // MARK: Frames

    func pollLoop() async {
        while !Task.isCancelled {
            if pacer.shouldPoll {
                pacer.inFlight = true
                let started = ContinuousClock.now
                do {
                    let frame = try await fetchFrame(vm: vm, client: client, separatePointer: screen.leadsPointer)
                    show(frame)
                    pacer.failing = false
                } catch {
                    if logFps, !pacer.failing { FileHandle.standardError.write(Data("viewer: disconnected: \(error)\n".utf8)) }
                    pacer.failing = true
                    inputState.disconnected()
                    screen.layer?.opacity = 0.45
                    setProblem(describeFailure(error).text)
                }
                pacer.inFlight = false
                let rest = pacer.nextDelay - (ContinuousClock.now - started)
                if rest > .zero { try? await Task.sleep(for: rest) }
            } else {
                try? await Task.sleep(for: .milliseconds(50))
            }
        }
    }

    func show(_ frame: Frame) {
        if logFps, pacer.failing { FileHandle.standardError.write(Data("viewer: frame stream recovered\n".utf8)) }
        // A nil ticket is a new connection too: frames without a connection ID would otherwise compare equal to it.
        let firstOfConnection = inputState.ticket.map { $0.connectionID != frame.connectionID || $0.screen != frame.screen } ?? true
        inputState.frameReceived(connectionID: frame.connectionID, screen: frame.screen, size: frame.size)
        screen.layer?.opacity = 1
        if screen.frameSize != frame.size {
            let first = screen.frameSize == .zero
            screen.frameSize = frame.size
            // A guest that follows the window must not resize it in turn; it is letterboxed until it catches up.
            if !fitsGuest || first {
                if !fitsGuest { window.contentAspectRatio = frame.size }
                let scale = min(1, 1280 / frame.size.width)
                window.setContentSize(NSSize(width: frame.size.width * scale, height: frame.size.height * scale))
            }
        }
        // A new connection may be a rebooted guest, back at its old size.
        if firstOfConnection {
            inputRefused = false  // agent control may be on again: the next input finds out
            Task { await updateFitting() }
            watchPointer()
        }
        screen.layer?.contents = frame.image
        screen.pointerShape = frame.pointer
        problem = nil
        refreshBanner()
        frames += 1
        payloadBytes += frame.payloadBytes
        frameTime += frame.roundTrip
        let now = ContinuousClock.now
        if logFps, now - lastLog >= .seconds(3) {
            func seconds(_ duration: Duration) -> Double { Double(duration.components.seconds) + Double(duration.components.attoseconds) / 1e18 }
            let secs = seconds(now - lastLog)
            let input = inputCount == 0 ? "n/a" : String(format: "%.0f ms", 1000 * seconds(inputTime) / Double(inputCount))
            FileHandle.standardError.write(Data(String(format: "viewer: %.1f fps, %.2f MiB/s frame payload, %.0f ms frame RTT, input RPC %@ (%dx%d)\n",
                Double(frames) / secs, Double(payloadBytes) / secs / 1_048_576, 1000 * seconds(frameTime) / Double(frames), input, Int(frame.size.width), Int(frame.size.height)).utf8))
            frames = 0
            payloadBytes = 0; frameTime = .zero; inputTime = .zero; inputCount = 0
            lastLog = now
        }
    }

    // MARK: Status banner

    var problem: String?
    func setProblem(_ text: String) { problem = text; refreshBanner() }

    func refreshBanner() {
        let text = problem ?? (inputRefused ? "Input refused: agent control is off for this VM (view only)" : readOnly ? "Read-only: input is not forwarded" : nil)
        banner.stringValue = text.map { " \($0) " } ?? ""
        banner.isHidden = text == nil
        screen.updatePointer()  // what the banner tells also decides whether input is taken
    }

    // MARK: Input

    func forward(_ op: InputOp) {
        guard !readOnly, !inputRefused, let ticket = inputState.ticket else { return }
        let isMove = if case .move = op { true } else { false }
        for next in backlog.add((ticket, op), isMove: isMove) { opsIn.yield(next) }
    }

    /// Delivers input in order, one call at a time.
    func sendLoop() async {
        for await (ticket, op) in ops {
            defer { if let move = backlog.finished() { opsIn.yield(move) } }
            guard !readOnly, !inputRefused, inputState.accepts(ticket) else { continue }
            let started = ContinuousClock.now
            do {
                try await deliver(op, on: ticket)
                inputTime += ContinuousClock.now - started
                inputCount += 1
            } catch {
                let f = describeFailure(error)
                if f.inputRefused { inputRefused = true } else {
                    inputState.disconnected()
                    if !f.stale { setProblem(f.text) }
                }
                refreshBanner()
            }
        }
    }

    func deliver(_ op: InputOp, on ticket: ViewerInputState.Ticket) async throws {
        let vm = vm, seen = ticket.seen
        func call<P: Encodable>(_ method: String, _ p: P) async throws {
            _ = try await client.call(method, try JSONValue(encoding: p), expectedConnectionID: ticket.connectionID)
        }
        switch op {
        case .move(let x, let y): try await call(Method.move, Params.Move(vm: vm, x: x, y: y, seen: seen))
        case .click(let x, let y, let b, let n): try await call(Method.click, Params.Click(vm: vm, x: x, y: y, button: b, count: n, seen: seen))
        case .drag(let f, let t): try await call(Method.drag, Params.Drag(vm: vm, fromX: f.0, fromY: f.1, toX: t.0, toY: t.1, seen: seen))
        case .scroll(let x, let y, let dx, let dy): try await call(Method.scroll, Params.Scroll(vm: vm, x: x, y: y, dx: dx, dy: dy, seen: seen))
        case .action(.type(let s)): try await call(Method.type, Params.TypeText(vm: vm, text: s, seen: seen))
        case .action(.key(let k)), .keyCombo(let k): try await call(Method.key, Params.Key(vm: vm, key: k, seen: seen))
        }
    }

    // MARK: Menu

    func installMenu() {
        let main = NSMenu()
        let appItem = NSMenuItem(); main.addItem(appItem)
        let appMenu = NSMenu(); appItem.submenu = appMenu
        appMenu.addItem(withTitle: "Quit Viewer", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        let inputItem = NSMenuItem(); main.addItem(inputItem)
        let inputMenu = NSMenu(title: "Input"); inputItem.submenu = inputMenu
        let cad = inputMenu.addItem(withTitle: "Send Ctrl+Alt+Delete", action: #selector(sendCAD), keyEquivalent: "")
        cad.target = self
        let ro = inputMenu.addItem(withTitle: "Read-only", action: #selector(toggleReadOnly), keyEquivalent: "")
        ro.target = self
        ro.state = readOnly ? .on : .off
        readOnlyItem = ro
        let viewItem = NSMenuItem(); main.addItem(viewItem)
        let viewMenu = NSMenu(title: "View"); viewItem.submenu = viewMenu
        let full = viewMenu.addItem(withTitle: "Enter Full Screen", action: #selector(NSWindow.toggleFullScreen(_:)), keyEquivalent: "f")
        full.keyEquivalentModifierMask = [.control, .command]
        NSApplication.shared.mainMenu = main
    }

    @objc func sendCAD() { forward(.keyCombo("ctrl+alt+delete")) }

    @objc func toggleReadOnly() {
        readOnly.toggle()
        if readOnly { fitTask?.cancel() }
        inputState.disconnected()  // the next frame then decides on fitting anew
        readOnlyItem?.state = readOnly ? .on : .off
        refreshBanner()
    }
}
