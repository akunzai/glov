import CoreGraphics
import Foundation
import GlovDaemonAPI
import Testing

@testable import GlovViewer

@Suite struct ViewerHintTests {
    @Test func saysWhereCtrlCEndsTheViewer() {
        #expect(viewerHint(vm: "win", host: nil, readOnly: false)
            == "Viewing win. To end, close the window or press Ctrl+C here; keys pressed in the window go to the VM.")
        #expect(viewerHint(vm: "win", host: "pc", readOnly: true) == "Viewing win @ pc. To end, close the window or press Ctrl+C here.")
    }
}

@Suite struct ViewerConnectionTests {
    @Test func inputRequiresAFrameAndNeverSurvivesADisconnect() throws {
        var state = ViewerInputState()
        #expect(state.ticket == nil)
        state.frameReceived(connectionID: "first")
        let first = try #require(state.ticket)
        #expect(state.accepts(first))
        state.disconnected()
        #expect(state.ticket == nil && !state.accepts(first))
        state.frameReceived(connectionID: "first")
        #expect(!state.accepts(first))
        let resumed = try #require(state.ticket)
        state.frameReceived(connectionID: "replacement")
        #expect(!state.accepts(resumed))
        #expect(state.accepts(try #require(state.ticket)))
    }

    @Test func inputBelongsToTheScreenAWindowsGlovdNamed() throws {
        var state = ViewerInputState()
        state.frameReceived(connectionID: "relay", screen: "7/0", size: CGSize(width: 1280, height: 800))
        let first = try #require(state.ticket)
        #expect(first.seen == Params.Seen(width: 1280, height: 800, connectionID: "7/0"))
        // It names its size, which glovd compares; a drag that began on it is another matter.
        state.frameReceived(connectionID: "relay", screen: "7/0", size: CGSize(width: 800, height: 600))
        #expect(state.accepts(first) && state.ticket != first)
        state.frameReceived(connectionID: "relay", screen: "8/0", size: CGSize(width: 800, height: 600))
        #expect(!state.accepts(first))
        state.frameReceived(connectionID: "mac", size: CGSize(width: 800, height: 600))
        #expect(state.ticket?.seen == nil)
    }

    @Test func staleInputIsNoFailureOfTheVM() {
        #expect(describeFailure(RPCError(code: RPCError.staleInput, message: "restarted")).stale)
        #expect(describeFailure(RemoteDaemonError.staleInput).stale)
        #expect(!describeFailure(RPCError(code: RPCError.failed, message: "restarted")).stale)
    }
}

@Suite struct CoordinateTests {
    // A 200x100 frame in a 400x400 view: scale 2, picture 400x200 centred, bars of 100 above and below.
    let frame = CGSize(width: 200, height: 100)
    let view = CGSize(width: 400, height: 400)

    @Test func fitsAndCentres() {
        #expect(fittedRect(frame: frame, in: view) == CGRect(x: 0, y: 100, width: 400, height: 200))
        #expect(fittedRect(frame: frame, in: CGSize(width: 100, height: 400)) == CGRect(x: 0, y: 175, width: 100, height: 50))
        #expect(fittedRect(frame: .zero, in: view) == .zero)
    }

    @Test func mapsViewPointsToTopLeftPixels() {
        // View origin is bottom-left: y 300 is the picture's top edge.
        #expect(guestPoint(CGPoint(x: 0, y: 299.9), viewSize: view, frame: frame)! == (0, 0))
        #expect(guestPoint(CGPoint(x: 200, y: 200), viewSize: view, frame: frame)! == (100, 50))
        #expect(guestPoint(CGPoint(x: 399, y: 101), viewSize: view, frame: frame)! == (199, 99))
    }

    @Test func rejectsTheLetterboxUnlessClamping() {
        #expect(guestPoint(CGPoint(x: 10, y: 50), viewSize: view, frame: frame) == nil)
        let c = guestPoint(CGPoint(x: -50, y: 50), viewSize: view, frame: frame, clamping: true)!
        #expect(c == (0, 99))
        let d = guestPoint(CGPoint(x: 900, y: 900), viewSize: view, frame: frame, clamping: true)!
        #expect(d == (199, 0))
    }
}

@Suite struct KeyMapperTests {
    /// On a Mac whose Latin layout is US, as in CI.
    @Test @MainActor func aKeyOfAnInputMethodTypesItsLatinCharacter() {
        #expect(KeyMapper.typeable("日", keyCode: 0) == "a")
        #expect(KeyMapper.typeable("日", keyCode: 0, shift: true) == "A")
        #expect(KeyMapper.typeable("日", keyCode: 0, capsLock: true) == "A")
        #expect(KeyMapper.typeable("，", keyCode: 43) == ",")
        #expect(KeyMapper.typeable("q", keyCode: 0) == "q", "a Latin layout's own character stays")
    }

    func act(_ code: UInt16, _ chars: String?, _ unmod: String? = nil, _ m: KeyModifiers = []) -> KeyAction? {
        KeyMapper.action(keyCode: code, characters: chars, unmodified: unmod ?? chars, modifiers: m)
    }

    @Test func printableTextIsTyped() {
        #expect(act(0, "a") == .type("a"))
        #expect(act(0, "A", "A", .shift) == .type("A"))
        #expect(act(18, "!", "!", .shift) == .type("!"))
    }

    @Test func namedKeysCarryModifiers() {
        #expect(act(36, "\r") == .key("enter"))
        #expect(act(123, "\u{F702}") == .key("left"))
        #expect(act(117, "\u{F728}", nil, [.control, .option]) == .key("ctrl+alt+delete"))
        #expect(act(122, "\u{F704}", nil, .shift) == .key("shift+f1"))
        #expect(act(49, " ") == .key("space"))
    }

    @Test func controlAndOptionUseTheUnmodifiedCharacter() {
        #expect(act(8, "\u{3}", "c", .control) == .key("ctrl+c"))
        #expect(act(3, "ƒ", "f", .option) == .key("alt+f"))
        #expect(act(3, "\u{6}", "F", [.control, .shift]) == .key("ctrl+shift+f"))
    }

    @Test func unsupportedInputIsDropped() {
        #expect(act(8, "c", nil, .command) == nil)
        #expect(act(0, "é") == nil)
        #expect(act(56, "") == nil)
        #expect(act(0, "\u{F700}") == nil)
    }
}

@Suite struct PacerTests {
    @Test func skipsWhileInFlightOrPaused() {
        var p = FramePacer()
        #expect(p.shouldPoll)
        p.inFlight = true
        #expect(!p.shouldPoll)
        p.inFlight = false
        p.paused = true
        #expect(!p.shouldPoll)
    }

    @Test func backsOffWhileFailing() {
        var p = FramePacer()
        #expect(p.nextDelay == .milliseconds(100))
        p.failing = true
        #expect(p.nextDelay == .seconds(1))
    }
}

@Test func inputRefusalIsRecognised() {
    struct E: Error, CustomStringConvertible { var description: String }
    #expect(describeFailure(E(description: "agent control is disabled for VM x")).inputRefused)
    #expect(!describeFailure(E(description: "VM x is not running")).inputRefused)
}

@Suite struct DisplayFitterTests {
    @Test func asksOncePerSizeInWholePointsAndWidthsOf8() {
        var f = DisplayFitter()
        #expect(f.request(for: CGSize(width: 1512.6, height: 950.2))! == (1512, 950))
        #expect(f.request(for: CGSize(width: 1512.9, height: 950)) == nil)
        #expect(f.request(for: CGSize(width: 1710, height: 1073))! == (1704, 1073), "the full-screen mode glovd sets")
        #expect(f.request(for: CGSize(width: 1280, height: 800))! == (1280, 800))
    }

    @Test func skipsSizesTheGuestRefusesAndClampsLargeOnes() {
        var f = DisplayFitter()
        #expect(f.request(for: CGSize(width: 300, height: 800)) == nil)
        #expect(f.request(for: CGSize(width: 9000, height: 5000))! == (8192, 5000))
        #expect(f.request(for: CGSize(width: 1000, height: 319)) == nil)
    }

    @Test func asksForTheSameSizeAgainAfterAFailureOrANewConnection() {
        var f = DisplayFitter()
        _ = f.request(for: CGSize(width: 1280, height: 800))
        #expect(f.failed() == (.seconds(2), true))
        #expect(f.request(for: CGSize(width: 1280, height: 800))! == (1280, 800))
        #expect(f.failed() == (.seconds(4), false))
        for _ in 0..<5 { _ = f.failed() }
        #expect(f.failed().retryAfter == .seconds(30))
        f.succeeded()
        #expect(f.failed().retryAfter == .seconds(2))
        f.reset()
        #expect(f.request(for: CGSize(width: 1280, height: 800))! == (1280, 800))
    }
}

@Suite struct ViewerPointerTests {
    @Test func onlyAWindowsGuestOnThisMacsQEMUIsKnownToDrawItsPointer() {
        #expect(framesShowPointer(engine: "qemu", guestOS: "windows", remote: false) == true)
        #expect(framesShowPointer(engine: "qemu", guestOS: "linux", remote: false) == false)
        #expect(framesShowPointer(engine: "qemu", guestOS: nil, remote: false) == nil)
        #expect(framesShowPointer(engine: "vz", guestOS: "linux", remote: false) == false)
        #expect(framesShowPointer(engine: "qemu", guestOS: "windows", remote: true) == false)
    }

    @Test func theMacsPointerHidesOnlyOverAPictureWhosePointerFollowsIt() {
        func look(shows: Bool = true, input: Bool = true, pressed: Bool = false) -> PointerLook {
            pointerLook(shape: nil, framesShowPointer: shows, takesInput: input, pressed: pressed)
        }
        #expect(look() == .hidden)
        #expect(look(shows: false) == .arrow)
        #expect(look(input: false) == .arrow)
        #expect(look(pressed: true) == .arrow)
    }

    @Test func theMacsPointerTakesTheShapeThatTheFramesLackWhileInputIsOn() {
        let shape = Results.Screenshot.Pointer(png: "x", hotX: 1, hotY: 2)
        #expect(pointerLook(shape: shape, framesShowPointer: true, takesInput: true, pressed: false) == .shape(shape))
        #expect(pointerLook(shape: shape, framesShowPointer: false, takesInput: true, pressed: true) == .shape(shape), "also remote, and in a drag")
        #expect(pointerLook(shape: shape, framesShowPointer: true, takesInput: false, pressed: false) == .arrow)
    }

    @Test func onlyASmallPointerThatPointsInsideItselfIsUsed() {
        func usable(_ width: UInt8, _ height: UInt8, big: UInt8 = 0, hot: (Int, Int) = (0, 0)) -> Bool {
            let header: [UInt8] = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13] + Array("IHDR".utf8) + [0, 0, big, width, 0, 0, 0, height]
            return pointerImage(.init(png: Data(header).base64EncodedString(), hotX: hot.0, hotY: hot.1)) != nil
        }
        #expect(usable(64, 64, hot: (63, 63)) && usable(32, 48))
        #expect(!usable(65, 64) && !usable(64, 65) && !usable(32, 32, big: 4))
        #expect(!usable(32, 32, hot: (32, 0)) && !usable(32, 32, hot: (0, -1)))
        #expect(pointerImage(.init(png: "bm90IGEgUE5H", hotX: 0, hotY: 0)) == nil)
    }

    @Test func theLatestMoveIsSentOnceEarlierInputIsDelivered() {
        var backlog = InputBacklog<String>()
        #expect(backlog.add("move 1", isMove: true) == ["move 1"])
        #expect(backlog.add("move 2", isMove: true) == [])
        #expect(backlog.add("move 3", isMove: true) == [])
        #expect(backlog.finished() == "move 3")
        #expect(backlog.finished() == nil)
        #expect(backlog.add("move 4", isMove: true) == ["move 4"])
    }

    @Test func slowTurnsOfTheWheelAddUp() {
        var wheel = WheelTurn()
        let ticks = (0..<20).map { _ in wheel.add(dx: 0, dy: 0.25).dy }
        #expect(ticks.reduce(0, +) == 5)
        #expect(wheel.add(dx: 0, dy: 0.75).dy == 0)
        #expect(wheel.add(dx: 0, dy: -1).dy == -1)  // the other way, at once
        #expect(wheel.add(dx: 2.5, dy: 0) == (2, 0))
    }

    @Test func aWaitingMoveGoesBeforeTheInputAfterIt() {
        var backlog = InputBacklog<String>()
        #expect(backlog.add("click", isMove: false) == ["click"])
        #expect(backlog.add("move", isMove: true) == [])
        #expect(backlog.add("key", isMove: false) == ["move", "key"])
        #expect(backlog.finished() == nil && backlog.finished() == nil && backlog.finished() == nil)
    }
}
