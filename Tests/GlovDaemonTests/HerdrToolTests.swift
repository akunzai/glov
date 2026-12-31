import Foundation
import GlovCore
import Testing

@testable import glov

@Suite struct HerdrToolTests {
    /// SIGALRM ends the child after 20 seconds, so a reader that leaves stderr full fails instead of hanging.
    @Test func aToolThatFillsStderrBeforeItEndsStillAnswers() async throws {
        let answer = await Blocking.run {
            try? HerdrTool.run("/usr/bin/perl", ["-e", "alarm 20; print STDERR 'e' x 1048576; print 'ok'"])
        }
        #expect(answer == Data("ok".utf8))
    }
}
