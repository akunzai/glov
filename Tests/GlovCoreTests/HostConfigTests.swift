import Foundation
import Testing

@testable import GlovCore

@Suite struct HostConfigTests {
    func tempDir() throws -> String {
        let path = FileManager.default.temporaryDirectory.appendingPathComponent("hostconfig-" + UUID().uuidString).path
        try FileManager.default.createDirectory(atPath: path, withIntermediateDirectories: true)
        return (path as NSString).resolvingSymlinksInPath
    }

    func write(_ path: String, _ text: String) throws {
        try FileManager.default.createDirectory(atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
        try Data(text.utf8).write(to: URL(fileURLWithPath: path))
    }

    @Test func linksArriveAsPlainFilesAndBrokenLinksCyclesAndCredentialsAreLeftOut() throws {
        let root = try tempDir(), staging = try tempDir()
        defer { for d in [root, staging] { try? FileManager.default.removeItem(atPath: d) } }
        let home = root + "/home", fm = FileManager.default
        try write(root + "/shared/AGENTS.md", "be brief")
        try write(root + "/shared/skills/review/SKILL.md", "review")
        try write(root + "/shared/skills/review/.credentials.json", "{}")
        try fm.createDirectory(atPath: home + "/.claude/skills", withIntermediateDirectories: true)
        try fm.createSymbolicLink(atPath: home + "/.claude/CLAUDE.md", withDestinationPath: root + "/shared/AGENTS.md")
        try fm.createSymbolicLink(atPath: home + "/.claude/skills/review", withDestinationPath: root + "/shared/skills/review")
        try fm.createSymbolicLink(atPath: home + "/.claude/skills/gone", withDestinationPath: root + "/nowhere")
        try fm.createSymbolicLink(atPath: home + "/.claude/skills/loop", withDestinationPath: home + "/.claude/skills")
        let copies = [
            HarnessProfile.HostCopy(host: ".claude/CLAUDE.md", guest: ".claude/CLAUDE.md"),
            .init(host: ".claude/skills", guest: ".claude/skills"),
            .init(host: ".claude/agents", guest: ".claude/agents"),
        ]
        let report = try HostConfig.stage(copies, hostHome: home, into: staging)
        #expect(report.copied.map(\.guest) == [".claude/CLAUDE.md", ".claude/skills"])
        #expect(report.files == 2 && report.bytes == 14)
        #expect(report.skipped == ["~/.claude/skills/gone (broken link)", "~/.claude/skills/loop (link cycle)", "~/.claude/skills/review/.credentials.json (credentials)"])
        #expect(try String(contentsOfFile: staging + "/.claude/CLAUDE.md", encoding: .utf8) == "be brief")
        #expect((try? fm.destinationOfSymbolicLink(atPath: staging + "/.claude/skills/review")) == nil)
        #expect(try String(contentsOfFile: staging + "/.claude/skills/review/SKILL.md", encoding: .utf8) == "review")
    }

    @Test func aCopyLeavesOutWhatItExceptsOnTheMacAndInTheGuest() async throws {
        let home = try tempDir(), guest = try tempDir(), fm = FileManager.default
        defer { for d in [home, guest] { try? fm.removeItem(atPath: d) } }
        for p in [".agents/AGENTS.md", ".agents/rules/a.md", ".agents/memories/m.md", ".claude/CLAUDE.md"] { try write(home + "/" + p, "x") }
        let copies: [HarnessProfile.HostCopy] = [
            .init(host: ".claude/CLAUDE.md", guest: ".claude/CLAUDE.md"), .init(host: ".agents", guest: ".agents", except: ["memories"]),
            .init(host: ".none", guest: ".none", except: ["x"]),
        ]
        #expect(HostConfig.expand(copies, hostHome: home).map(\.host) == [".claude/CLAUDE.md", ".agents/AGENTS.md", ".agents/rules"])

        for p in [".agents/memories/kept.md", ".agents/old.md", ".agents/.hidden", ".agents/rules/old.md", ".claude/CLAUDE.md", ".claude/settings.json"] { try write(guest + "/" + p, "x") }
        let argv = HostConfig.removal(copies, guestHome: guest)
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/sh")
        p.arguments = Array(argv.dropFirst())
        try await runToExit(p)
        #expect(p.terminationStatus == 0)
        let left = try fm.subpathsOfDirectory(atPath: guest).sorted()
        #expect(left == [".agents", ".agents/memories", ".agents/memories/kept.md", ".claude", ".claude/settings.json"])
    }

    @Test func aLinkNeitherCarriesWhatACopyExceptsNorLetsAnInstallEmptyItsTarget() async throws {
        let home = try tempDir(), staging = try tempDir(), guest = try tempDir(), fm = FileManager.default
        defer { for d in [home, staging, guest] { try? fm.removeItem(atPath: d) } }
        for p in [".agents/AGENTS.md", ".agents/rules/a.md", ".agents/memories/m.md"] { try write(home + "/" + p, "x") }
        for p in [".agents/skills/s/.git/config", ".agents/skills/s/.ENV"] { try write(home + "/" + p, "x") }
        try fm.createSymbolicLink(atPath: home + "/.agents/notes", withDestinationPath: "memories")
        try fm.createSymbolicLink(atPath: home + "/.agents/rules/all", withDestinationPath: home + "/.agents")
        let copies: [HarnessProfile.HostCopy] = [.init(host: ".claude/CLAUDE.md", guest: ".claude/CLAUDE.md"), .init(host: ".agents", guest: ".agents", except: ["memories"])]
        let report = try HostConfig.stage(copies, hostHome: home, into: staging)
        #expect(report.skipped.contains("~/.agents/notes (never copied)") && report.skipped.contains("~/.agents/rules/all/memories (never copied)"), "\(report.skipped)")
        #expect(report.skipped.contains("~/.agents/skills/s/.git (never copied)") && report.skipped.contains("~/.agents/skills/s/.ENV (credentials)"), "\(report.skipped)")
        #expect(try !fm.subpathsOfDirectory(atPath: staging).contains { $0.hasSuffix("m.md") })

        try write(guest + "/.claude/CLAUDE.md", "x")
        try fm.createSymbolicLink(atPath: guest + "/.agents", withDestinationPath: home + "/.agents")
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/sh")
        p.arguments = Array(HostConfig.removal(copies, guestHome: guest).dropFirst())
        p.standardError = FileHandle.nullDevice
        try await runToExit(p)
        #expect(p.terminationStatus == 1)
        #expect(fm.fileExists(atPath: home + "/.agents/AGENTS.md") && fm.fileExists(atPath: guest + "/.claude/CLAUDE.md"))
    }

    @Test func aCopyOverTheLimitStopsAndSaysWhere() throws {
        let home = try tempDir(), staging = try tempDir()
        defer { for d in [home, staging] { try? FileManager.default.removeItem(atPath: d) } }
        try Data(count: (1 << 20) + 1).write(to: URL(fileURLWithPath: home + "/big"))
        let copies: [HarnessProfile.HostCopy] = [.init(host: "big", guest: "big")]
        let error = #expect(throws: HostConfig.TooLarge.self) { try HostConfig.stage(copies, hostHome: home, into: staging, maxMiB: 1) }
        #expect(error?.description.contains("1 MiB at ~/big") == true && error?.description.contains("GLOV_HOST_CONFIG_MAX_MIB") == true)
        #expect(try HostConfig.stage(copies, hostHome: home, into: staging, maxMiB: 2).copied.count == 1)
    }

    @Test func theLimitComesFromTheEnvironmentAndABadOneIsRefused() throws {
        #expect(try HostConfig.maxMiB(environment: [:]) == 256)
        #expect(try HostConfig.maxMiB(environment: ["GLOV_HOST_CONFIG_MAX_MIB": ""]) == 256)
        #expect(try HostConfig.maxMiB(environment: ["GLOV_HOST_CONFIG_MAX_MIB": "512"]) == 512)
        for bad in ["0", "-1", "+5", "1.5", "64MiB", " 64", "1048577", "99999999999999999999"] {
            #expect(throws: HostConfig.BadLimit.self, "\(bad)") { try HostConfig.maxMiB(environment: ["GLOV_HOST_CONFIG_MAX_MIB": bad]) }
        }
    }

    @Test func theFormatRefusesCredentialsEscapesAndWhatGlovWrites() {
        let files = [HarnessProfile.File(path: ".codex/config.toml", json: nil, text: "")]
        #expect(HostConfig.problems([
            .init(host: ".codex/auth.json", guest: ".codex/auth.json"),
            .init(host: "../etc", guest: "/etc"),
            .init(host: ".codex", guest: ".codex"),
            .init(host: ".codex/AGENTS.md", guest: ".codex/AGENTS.md"),
        ], files: files) == [
            "hostConfig .codex/auth.json: holds credentials, which are never copied",
            "hostConfig .codex/auth.json: holds credentials, which are never copied",
            "hostConfig ../etc: give a relative path inside the home directory",
            "hostConfig /etc: give a relative path inside the home directory",
            "hostConfig .codex: overlaps .codex/config.toml, which glov writes",
        ])
        for p in HarnessProfile.all {
            #expect(p.hostConfig?.contains(.init(host: ".agents", guest: ".agents", except: ["memories", ".git"])) == true, "\(p.name)")
        }
    }
}
