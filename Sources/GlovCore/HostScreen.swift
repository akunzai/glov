import AppKit

/// The Mac's screen, for sizing a guest display to it.
public enum HostScreen {
    /// The size, in points, of a full-screen window's content on the screen with the menu bar: the whole screen less
    /// the camera housing's strip at the top, which full-screen windows keep clear of, as a guest screen
    /// (`PixelSize.screen(fitting:)`). Nil without a screen (a headless session).
    public static func fullScreenSize() async -> PixelSize? {
        await MainActor.run {
            guard let screen = NSScreen.screens.first else { return nil }
            return fullScreenSize(frame: screen.frame.size, topInset: screen.safeAreaInsets.top)
        }
    }

    static func fullScreenSize(frame: CGSize, topInset: CGFloat) -> PixelSize? {
        PixelSize.screen(fitting: Int(frame.width.rounded(.down)), Int((frame.height - topInset).rounded(.down)))
    }
}
