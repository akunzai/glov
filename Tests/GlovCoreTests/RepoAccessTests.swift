import Foundation
import Testing

@testable import GlovCore

/// The shared repository cases (`testdata/egress/repos.json`), which the Windows edition's tests read too.
@Suite struct RepoAccessTests {
    let fixture: [String: Any] = {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try! Data(contentsOf: root.appendingPathComponent("testdata/egress/repos.json"))
        return try! JSONSerialization.jsonObject(with: data) as! [String: Any]
    }()

    func cases(_ key: String, in object: [String: Any]? = nil) -> [[String: Any]] { (object ?? fixture)[key] as! [[String: Any]] }

    /// A JSON value that may be null, as Swift reads it.
    func optional(_ v: Any?) -> String? { v as? String }

    /// A target as the fixture writes it.
    func describe(_ target: RepoTarget) -> String {
        switch target {
        case .repo(let repo): "repo:\(repo)"
        case .none: "none"
        case .graphQL: "graphQL"
        case .unknown: "unknown"
        }
    }

    @Test func patternsNormalizeAndRefuseWhatIsNotARepository() {
        for c in cases("patterns") {
            #expect(RepoPattern(c["text"] as! String)?.text == c["pattern"] as? String, "\(c["text"]!)")
        }
        for bad in fixture["invalidPatterns"] as! [String] { #expect(RepoPattern(bad) == nil, "\(bad)") }
        for c in cases("matches") {
            let pattern = RepoPattern(c["pattern"] as! String)!
            #expect(pattern.matches(host: c["host"] as! String, repo: c["repo"] as! String) == c["matches"] as! Bool, "\(c)")
        }
        for c in cases("repoHosts") {
            #expect(RepoAccess.repoHost(Forge(rawValue: c["forge"] as! String)!, c["host"] as! String) == c["repoHost"] as! String, "\(c)")
        }
    }

    @Test func pathsNameTheirRepository() {
        let targets = cases("targets")
        #expect(!targets.isEmpty)
        for c in targets {
            let target = RepoAccess.target(Forge(rawValue: c["forge"] as! String)!, host: c["host"] as! String, path: c["path"] as! String)
            #expect(describe(target) == c["target"] as! String, "\(c["host"]!)\(c["path"]!)")
        }
    }

    @Test func onlyAllowedRepositoriesAndReadsOfNoRepositoryPass() {
        let refusals = fixture["refusals"] as! [String: Any]
        let allowed = (refusals["allowed"] as! [String]).map { RepoPattern($0)! }
        for c in cases("cases", in: refusals) {
            let text = c["target"] as! String
            let target: RepoTarget = switch text {
            case "none": .none
            case "graphQL": .graphQL
            default: .repo(String(text.dropFirst("repo:".count)))
            }
            #expect(RepoAccess.refusal(target, method: c["method"] as! String, host: c["host"] as! String, allowed: allowed) == optional(c["refusal"]),
                    "\(c["method"]!) \(text) on \(c["host"]!)")
        }
        #expect(RepoAccess.refusal(.unknown("why"), method: "GET", host: "github.com", allowed: allowed) == "why")
    }

    /// What was checked is what goes on: every value the forge may read, and nothing else.
    @Test func aGraphQLRequestIsWrittenAnew() throws {
        let body = #"{"operationName":"Q","extensions":{"x":1},"variables":{"n":9007199254740993,"f":1.5,"b":true,"z":null,"s":"é\"\\","l":[{"a":[]}]},"query":"query Q { viewer { login } }"}"#
        let sent = try JSONSerialization.jsonObject(with: GraphQLRepos.parse(Data(body.utf8)).get().body) as! NSDictionary
        #expect(sent == [
            "operationName": "Q", "query": "query Q { viewer { login } }",
            "variables": ["n": 9_007_199_254_740_993, "f": 1.5, "b": true, "z": NSNull(), "s": "é\"\\", "l": [["a": [Any]()]]] as [String: Any],
        ])
    }

    /// glovd reads requests on threads with 512 KiB of stack, as this one.
    @Test func deepRequestsAreRefusedOnASmallStack() {
        let deep = 2000
        let list = String(repeating: "[", count: deep) + String(repeating: "]", count: deep)
        let nested = 400
        let variables = String(repeating: "[", count: nested) + "\"PR_app\"" + String(repeating: "]", count: nested)
        let bodies = [
            #"{"query":"\#(String(repeating: "{a", count: deep) + String(repeating: "}", count: deep))"}"#,
            #"{"query":"{ viewer(x: \#(list)) { login } }"}"#,
            #"{"query":"{ viewer { login } }","variables":{"x":\#(list)}}"#,
            #"{"query":"mutation($i: X) { addReaction(input: {subjectId: $i}) { clientMutationId } }","variables":{"i":\#(variables)}}"#,
        ]
        let done = DispatchSemaphore(value: 0)
        let thread = Thread {
            for body in bodies {
                if case .success(let r) = GraphQLRepos.parse(Data(body.utf8)) { _ = GraphQLRepos.refusal(r, host: "github.com", nodes: [:]) { _ in false } }
            }
            done.signal()
        }
        thread.stackSize = 512 << 10
        thread.start()
        done.wait()
    }

    /// One large variable that every field names is read again for each.
    @Test func aGraphQLRequestCostsNoMoreThanItsBudget() throws {
        let ids = #"[""# + String(repeating: #"a",""#, count: 20_000) + #"a"]"#
        func body(_ query: String, _ v: String) -> Data { Data(#"{"query":"\#(query)","variables":{"v":\#(v)}}"#.utf8) }
        let start = ContinuousClock.now
        for data in [
            body("mutation($v:I){" + String(repeating: "a(b:$v)", count: 2000) + "}", #"{"ids":\#(ids)}"#),
            body("mutation($v:I){" + String(repeating: "...F ", count: 2000) + "} fragment F on M{a(b:{ids:$v})}", ids),
        ] {
            guard case .failure(let r) = GraphQLRepos.parse(data) else { Issue.record("allowed"); continue }
            #expect(r.reason == "a GraphQL query nested too deep or too large")
        }
        let nested = body("mutation($v:I){a(b:$v)}", #"{"ids":"# + String(repeating: "[", count: 100) + ids + String(repeating: "]", count: 100) + "}")
        #expect(try GraphQLRepos.parse(nested).get().nodeIDs == ["a"])
        #expect(ContinuousClock.now - start < .seconds(10))
    }

    @Test func graphQLRequestsReachOnlyAllowedRepositories() throws {
        let g = fixture["graphQL"] as! [String: Any]
        let host = g["host"] as! String, allowed = g["allowed"] as! [String]
        let nodes = (g["nodes"] as! [String: Any]).mapValues { optional($0) }
        func body(_ c: [String: Any]) -> Data {
            try! JSONSerialization.data(withJSONObject: ["query": c["query"]!, "variables": c["variables"] ?? [:]])
        }
        /// Why the request is refused, or nil; a parse failure is a refusal too.
        func refusal(_ c: [String: Any]) -> String? {
            switch GraphQLRepos.parse(body(c)) {
            case .failure(let r): r.reason
            case .success(let request): GraphQLRepos.refusal(request, host: host, nodes: nodes) { allowed.contains($0) }
            }
        }
        for c in cases("allowedRequests", in: g) {
            let why = refusal(c)
            #expect(why == nil, "refused (\(why ?? "")): \(c["query"]!)")
        }
        for c in cases("refusedRequests", in: g) {
            let why = refusal(c)
            #expect(why != nil, "allowed: \(c["query"]!)")
            if let want = optional(c["refusal"]) { #expect(why == want, "\(c["query"]!)") }
        }
        for c in cases("refusedBodies", in: g) {
            if case .failure(let r) = GraphQLRepos.parse(Data((c["body"] as! String).utf8)) {
                #expect(r.reason == c["refusal"] as! String, "\(c["body"]!)")
            } else {
                Issue.record("allowed: \(c["body"]!)")
            }
        }
        for body in (g["twiceKeyed"] as! [String: Any])["bodies"] as! [String] {
            guard case .success(let request) = GraphQLRepos.parse(Data(body.utf8)) else { continue }
            let sent = try JSONSerialization.jsonObject(with: request.body) as! [String: Any]
            #expect(refusal(["query": sent["query"]!]) != nil || !String(decoding: request.body, as: UTF8.self).contains("evil"), "\(body)")
        }
        for c in cases("nodeIDs", in: g) {
            #expect(try GraphQLRepos.parse(body(c)).get().nodeIDs == Set(c["nodeIDs"] as! [String]), "\(c["query"]!)")
        }
    }
}
