import CoreGraphics
import Foundation

/// The guest's pointer: its image, and where the guest has it on its screen.
public struct GuestPointer: Sendable, Equatable {
    /// The top left corner of the image, in the guest's pixels.
    public var x: Int, y: Int
    /// The point of the image that points.
    public var hotX: Int, hotY: Int
    public var width: Int, height: Int
    /// Rows of premultiplied BGRA pixels, without padding.
    public var pixels: Data

    var image: CGImage? {
        guard width > 0, height > 0, pixels.count == width * height * 4, let provider = CGDataProvider(data: pixels as CFData) else { return nil }
        return CGImage(
            width: width, height: height, bitsPerComponent: 8, bitsPerPixel: 32, bytesPerRow: width * 4,
            space: CGColorSpace(name: CGColorSpace.sRGB)!,
            bitmapInfo: CGBitmapInfo(rawValue: CGImageAlphaInfo.premultipliedFirst.rawValue | CGBitmapInfo.byteOrder32Little.rawValue),
            provider: provider, decode: nil, shouldInterpolate: false, intent: .defaultIntent)
    }

    /// The image alone, as a PNG.
    public func png() throws -> Data {
        guard let image else { throw GlovError.screenshotFailed("bad pointer image") }
        return try ImageProcessing.png(image)
    }
}

/// What QEMU's display last said of the guest's pointer, from the calls it makes to a listener.
/// https://www.qemu.org/docs/master/interop/dbus-display.html#org-qemu-display1-listener-interface
struct PointerState: Sendable {
    private var shape: GuestPointer?
    private var at = (x: 0, y: 0)
    private var on = false
    /// QEMU told where the pointer is, which it does as soon as a listener connects.
    private(set) var told = false

    /// Nil also where the pointer is part of the frame: Windows draws one its driver cannot take, such as its
    /// two-colour text pointer, and hides the driver's meanwhile.
    var visible: GuestPointer? {
        // viogpudo of virtio-win 0.1.302 hides the pointer by moving it to (0, 0), so one really there is missed too.
        // https://github.com/virtio-win/kvm-guest-drivers-windows/commit/8972250be
        guard on, let shape, shape.x != 0 || shape.y != 0 else { return nil }
        return shape
    }

    mutating func take(_ call: DBus.Message) {
        let b = call.body
        func int(_ i: Int) -> Int { Int(Int32(bitPattern: DBus.u32(b, i * 4))) }
        switch (call.member, call.signature) {
        case ("MouseSet", "iii") where b.count >= 12:
            at = (int(0), int(1))
            on = int(2) != 0
            told = true
            shape?.x = at.x
            shape?.y = at.y
        case ("CursorDefine", "iiiiay") where b.count >= 20:
            let (width, height, count) = (int(0), int(1), int(4))
            guard (1...512).contains(width), (1...512).contains(height), count == width * height * 4, b.count >= 20 + count else { return }
            shape = GuestPointer(x: at.x, y: at.y, hotX: int(2), hotY: int(3), width: width, height: height, pixels: Data(b[20..<(20 + count)]))
        default: break
        }
    }
}

/// Follows the guest's pointer as a listener of QEMU's D-Bus display, on a thread of its own, until no one has asked for
/// the pointer for `idle` or QEMU is gone.
final class PointerFeed: @unchecked Sendable {
    private let lock = NSLock()
    private var state = PointerState()
    private var used = ContinuousClock.now
    private var ended = false
    private let idle: Duration

    /// Takes over `fd`, one end of a socket pair whose other end goes to QEMU's `RegisterListener`.
    init(fd: Int32, idle: Duration = .seconds(10)) {
        self.idle = idle
        Thread.detachNewThread { [self] in
            defer { end() }
            guard let peer = try? DBusPeer(fd: fd) else { return }
            defer { peer.close() }
            // With this interface QEMU shares its frames' memory once and then tells only what changed; without it, it
            // would send every changed pixel here, where no one looks at them.
            try? peer.serve(interfaces: ["org.qemu.Display1.Listener.Unix.Map"], until: isDone) { call in
                lock.withLock { state.take(call) }
            }
        }
    }

    private func isDone() -> Bool { lock.withLock { ended || ContinuousClock.now - used > idle } }

    func end() { lock.withLock { ended = true } }

    /// The latest state; nil once the feed ended.
    func pointer() -> PointerState? {
        lock.withLock {
            guard !ended else { return nil }
            used = .now
            return state
        }
    }

    /// Returns once QEMU told where the pointer is, or after `limit`.
    func ready(limit: Duration = .milliseconds(500)) async {
        let deadline = ContinuousClock.now + limit
        while ContinuousClock.now < deadline, pointer()?.told == false { try? await Task.sleep(for: .milliseconds(5)) }
    }
}
