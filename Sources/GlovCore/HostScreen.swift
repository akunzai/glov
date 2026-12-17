import AppKit

/// The Mac's screen, for sizing a guest display to it.
public enum HostScreen {
    /// The size, in points, of a full-screen window's content on the screen with the menu bar: the whole screen less
    /// the camera housing's strip at the top, which full-screen windows keep clear of. The width is rounded down to a
    /// multiple of 8: viogpudo (virtio-win 0.1.302) draws a mode of another width with a skewed row stride, so a
    /// 1710-wide screen came out sheared while 1512 and 1728 did not. Nil without a screen (a headless session).
    public static func fullScreenSize() async -> PixelSize? {
        await MainActor.run {
            guard let screen = NSScreen.screens.first else { return nil }
            return fullScreenSize(frame: screen.frame.size, topInset: screen.safeAreaInsets.top)
        }
    }

    static func fullScreenSize(frame: CGSize, topInset: CGFloat) -> PixelSize? {
        let w = Int(frame.width.rounded(.down)) / 8 * 8, h = Int((frame.height - topInset).rounded(.down))
        return w > 0 && h > 0 ? PixelSize(width: w, height: h) : nil
    }
}
