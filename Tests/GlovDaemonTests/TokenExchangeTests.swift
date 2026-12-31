import Foundation
import GlovCore
import NIOSSL
import Synchronization
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

@Suite struct TokenExchangeTests {
    @Test func theEndpointsOfSubscribedHarnessesKeepTheirTokensUnderVMNames() {
        let endpoints = TokenExchange.endpoints(vm: "box", subscriptions: ["codex"])
        let token = endpoints.first { $0.path == "/oauth/token" }
        #expect(token?.host == "auth.openai.com")
        #expect(token?.answer["access_token"] == .init(name: "box.codex.access", hosts: ["chatgpt.com"]))
        #expect(token?.answer["refresh_token"] == .init(name: "box.codex.refresh", hosts: ["auth.openai.com"]))
        #expect(TokenExchange.endpoints(vm: "box", subscriptions: []).isEmpty)
    }

    @Test func wholePlaceholderValuesInFormAndJSONBodiesGetTheirValues() throws {
        let form = Data("grant_type=refresh_token&refresh_token=glov-secret%3Abox.codex.refresh&note=glov-secret:x+y".utf8)
        #expect(TokenExchange.names(in: form, .form) == ["box.codex.refresh"])
        let swapped = try #require(TokenExchange.substitute(form, .form, values: ["box.codex.refresh": "r/1 +="]))
        #expect(String(decoding: swapped, as: UTF8.self) == "grant_type=refresh_token&refresh_token=r%2F1%20%2B%3D&note=glov-secret:x+y")

        let json = Data(#"{"grant_type":"refresh_token","refresh_token":"glov-secret:box.codex.refresh","n":1}"#.utf8)
        #expect(TokenExchange.names(in: json, .json) == ["box.codex.refresh"])
        let object = try JSONSerialization.jsonObject(with: try #require(TokenExchange.substitute(json, .json, values: ["box.codex.refresh": "r1"]))) as? [String: Any]
        #expect(object?["refresh_token"] as? String == "r1" && object?["n"] as? Int == 1)
        #expect(TokenExchange.substitute(Data("{".utf8), .json, values: [:]) == nil)
        // Read as minus infinity, which JSONSerialization cannot write.
        #expect(TokenExchange.substitute(Data("{\"a\":-1e400}".utf8), .json, values: [:]) == nil)
        #expect(TokenExchange.format("application/json; charset=utf-8") == .json)
        #expect(TokenExchange.format("application/x-www-form-urlencoded") == .form)
        #expect(TokenExchange.format("text/plain") == nil)
    }

    @Test func aChunkedAnswerIsReadWholeAndReframed() throws {
        let raw = Data("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: application/json\r\n\r\n5\r\n{\"a\":\r\n4\r\n\"b\"}\r\n0\r\n\r\n".utf8)
        let response = try #require(TokenExchange.parse(raw))
        #expect(response.status == 200 && String(decoding: response.body, as: UTF8.self) == #"{"a":"b"}"#)
        #expect(String(decoding: response.framed, as: UTF8.self)
            == "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 9\r\nConnection: close\r\n\r\n{\"a\":\"b\"}")
        #expect(TokenExchange.parse(Data("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nshort".utf8)) == nil)
        #expect(TokenExchange.parse(Data("HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\n\r\nx".utf8)) == nil)
    }

    @Test(arguments: [
        "Content-Length: -1\r\n\r\nx", "Transfer-Encoding: chunked\r\n\r\n-5\r\nabcde\r\n0\r\n\r\n",
        "Transfer-Encoding: chunked\r\n\r\n7fffffffffffffff\r\nabcde\r\n0\r\n\r\n",
    ]) func anImpossibleLengthIsNoAnswer(_ rest: String) {
        #expect(TokenExchange.parse(Data("HTTP/1.1 200 OK\r\n\(rest)".utf8)) == nil)
    }

    /// RFC 6749, section 6: the server may leave the refresh token as it is, and may then send it again.
    @Test func aRefreshTokenThatStaysTheSameIsKeptNotItsPlaceholder() throws {
        let refresh = TokenExchange.Endpoint.Kept(name: "box.codex.refresh", hosts: ["auth.openai.com"])
        let answer = { (status: Int, body: String) in
            TokenExchange.answer(
                .init(status: status, statusLine: "", headers: [], body: Data(body.utf8)), keeping: ["refresh_token": refresh],
                sent: ["box.codex.refresh": "R1REAL"]
            ).map { (body: $0.response.body, kept: $0.kept) }
        }
        let (body, kept) = try #require(answer(200, #"{"refresh_token":"R1REAL","echo":"R1REAL"}"#))
        #expect(kept.map(\.0) == [refresh] && kept.map(\.1) == ["R1REAL"])
        let object = try JSONSerialization.jsonObject(with: body) as? [String: String]
        #expect(object == ["refresh_token": "glov-secret:box.codex.refresh", "echo": "glov-secret:box.codex.refresh"])
        let refused = try #require(answer(400, "bad R1REAL"))
        #expect(refused.kept.isEmpty && String(decoding: refused.body, as: UTF8.self) == "bad glov-secret:box.codex.refresh")
        #expect(answer(200, "R1REAL") == nil)
        #expect(answer(200, #"{"refresh_token":"glov-secret:box.codex.refresh"}"#)?.kept.isEmpty == true, "a placeholder is no token")
    }

    /// Neither the interim response before the answer, nor the head, nor another spelling may carry a token past the Mac.
    @Test(arguments: [
        "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: x\r\n\r\nHTTP/1.1 200 OK\r\nX-Token: A1/REAL\r\n\r\n"
            + #"{"access_token":"A1/REAL","token":"A1/REAL","again":"A1\/REAL"}"#,
        "HTTP/1.1 400 R1/REAL\r\nWWW-Authenticate: Bearer error=\"R1/REAL\"\r\n\r\n" + #"{"e":"R1\/REAL","form":"R1%2FREAL"}"#,
    ]) func noTokenReachesTheGuestAroundTheAnswersFields(_ raw: String) throws {
        let access = TokenExchange.Endpoint.Kept(name: "box.codex.access", hosts: ["chatgpt.com"])
        let response = try #require(TokenExchange.parse(Data(raw.utf8)))
        let (guest, kept) = try #require(TokenExchange.answer(response, keeping: ["access_token": access], sent: ["box.codex.refresh": "R1/REAL"]))
        let text = String(decoding: guest.framed, as: UTF8.self)
        #expect(!text.contains("REAL") && text.hasPrefix("HTTP/1.1 \(response.status)"), "\(text)")
        #expect(kept.map(\.1) == (response.status == 200 ? ["A1/REAL"] : []))
    }

    @Test func anotherProtocolIsNoAnswer() {
        #expect(TokenExchange.parse(Data("HTTP/1.1 101 Switching Protocols\r\n\r\nx".utf8)) == nil)
    }

    @Test func aValueThatItsPlaceholderHoldsIsMaskedOnce() {
        #expect(String(decoding: TokenExchange.masking([("box.codex", "codex")], in: Data("a codex glov-secret:box.codex".utf8)), as: UTF8.self)
            == "a glov-secret:box.codex glov-secret:box.codex")
    }

    @Test func theAnswerKeepsDeclaredTokensAndGivesPlaceholders() throws {
        let kept = TokenExchange.keep(Data(#"{"access_token":"A","id_token":"I","expires_in":3600}"#.utf8), answer: [
            "access_token": .init(name: "box.codex.access", hosts: ["chatgpt.com"]),
            "refresh_token": .init(name: "box.codex.refresh", hosts: ["auth.openai.com"]),
        ])
        let (body, tokens) = try #require(kept)
        #expect(tokens.map(\.0.name) == ["box.codex.access"] && tokens.map(\.1) == ["A"])
        let object = try JSONSerialization.jsonObject(with: body) as? [String: Any]
        #expect(object?["access_token"] as? String == "glov-secret:box.codex.access" && object?["id_token"] as? String == "I")
        #expect(TokenExchange.keep(Data("[]".utf8), answer: [:]) == nil)
    }

    /// The secrets a fake broker holds.
    final class Store: Sendable {
        let values = Mutex<[String: (hosts: [String], value: String)]>([:])
        var definitions: [SecretDefinition] {
            values.withLock { $0.map { try! SecretDefinition(name: $0.key, source: .keychain, hosts: $0.value.hosts) } }
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func signInAndRefreshKeepTheTokensOnTheMacAndTheGuestSeesPlaceholders() async throws {
        let home = GlovHome(path: try shortTempDir()), upstreamHome = GlovHome(path: try shortTempDir())
        defer { for h in [home, upstreamHome] { try? FileManager.default.removeItem(atPath: h.path) } }
        let round = Mutex(0)
        let upstream = try SecretSubstitutionTests.Upstream(home: upstreamHome, host: "auth.openai.com") { request in
            let n = round.withLock { $0 += 1; return $0 }
            if request.contains("bad") { return "HTTP/1.1 401 Unauthorized\r\nContent-Length: 4\r\nConnection: close\r\n\r\nnope" }
            if request.contains("echo") {
                let body = "invalid: " + (request.components(separatedBy: "\r\n\r\n").last ?? "")
                return "HTTP/1.1 400 Bad Request\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)"
            }
            let body = #"{"access_token":"A\#(n)REAL","refresh_token":"R\#(n)REAL","id_token":"I"}"#
            return "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n\(String(body.utf8.count, radix: 16))\r\n\(body)\r\n0\r\n\r\n"
        }
        defer { upstream.channel.close(promise: nil) }
        let ca = try EgressCA.loadOrCreate(home: home)
        let tls = try EgressTLS(ca: ca, upstreamTrust: .certificates([try NIOSSLCertificate(bytes: Array(upstream.ca.certificatePEM.utf8), format: .pem)]))
        let store = Store(), lines = Mutex<[String]>([]), failing = Mutex(false)
        let port = upstream.port
        let proxy = EgressProxy(
            vm: "box",
            egress: { .init(allow: ["auth.openai.com", "chatgpt.com"], secrets: ["box.codex.access", "box.codex.refresh"], subscriptions: ["codex"]) },
            resolve: { _, _ in ["93.184.215.14"] }, localAddresses: { [] }, connect: { _, _ in EgressNet.connect("127.0.0.1", port) },
            log: { r in lines.withLock { $0.append(r.line) } }, tls: tls, secretDefinitions: { store.definitions },
            secretValue: { name in try store.values.withLock { try #require($0[name]).value } },
            storeSecret: { name, hosts, value in
                if failing.withLock({ $0 }) { throw CancellationError() }
                store.values.withLock { $0[name] = (hosts, value) }
            })
        func post(_ body: String, type: String) -> String {
            "POST /oauth/token HTTP/1.1\r\nHost: auth.openai.com\r\nContent-Type: \(type)\r\nAccept-Encoding: gzip\r\nExpect: 100-continue\r\nContent-Length: \(body.utf8.count)\r\n\r\n\(body)"
        }

        // Sign-in: no secret exists yet, the code goes up as it is, and the tokens of the answer stay here.
        let signIn = try await SecretSubstitutionTests().exchange(
            proxy, host: "auth.openai.com", post("grant_type=authorization_code&code=c1", type: "application/x-www-form-urlencoded"), trust: ca)
        #expect(signIn.hasPrefix("HTTP/1.1 200 OK") && !signIn.contains("REAL"), "\(signIn)")
        #expect(signIn.contains(#""access_token":"glov-secret:box.codex.access""#) && signIn.contains(#""id_token":"I""#))
        #expect(store.values.withLock { $0["box.codex.access"]?.value } == "A1REAL")
        #expect(store.values.withLock { $0["box.codex.refresh"]?.hosts } == ["auth.openai.com"])
        let first = try #require(upstream.heads.list.withLock { $0.first })
        #expect(first.hasSuffix("Content-Length: 37\r\nConnection: close\r\n\r\ngrant_type=authorization_code&code=c1") && !first.contains("gzip"), "\(first)")
        // A connection is logged after the guest got its answer: wait, or the next one's line can come first.
        await eventually { lines.withLock { $0.count } == 1 }

        // Refresh: the real refresh token goes up in the body, and the rotated one replaces it here.
        let refresh = try await SecretSubstitutionTests().exchange(
            proxy, host: "auth.openai.com", post(#"{"grant_type":"refresh_token","refresh_token":"glov-secret:box.codex.refresh"}"#, type: "application/json"),
            trust: ca)
        #expect(refresh.contains(#""refresh_token":"glov-secret:box.codex.refresh""#) && !refresh.contains("REAL"), "\(refresh)")
        #expect(upstream.heads.list.withLock { $0.last }?.contains(#""refresh_token":"R1REAL""#) == true)
        #expect(store.values.withLock { $0["box.codex.refresh"]?.value } == "R2REAL")
        await eventually { lines.withLock { $0.count } == 2 }

        // A refusal passes through untouched; a token that cannot be kept never reaches the guest.
        let refused = try await SecretSubstitutionTests().exchange(proxy, host: "auth.openai.com", post("code=bad", type: "application/x-www-form-urlencoded"), trust: ca)
        #expect(refused.hasPrefix("HTTP/1.1 401") && refused.hasSuffix("nope"))
        await eventually { lines.withLock { $0.count } == 3 }
        let echoed = try await SecretSubstitutionTests().exchange(
            proxy, host: "auth.openai.com", post("echo=1&refresh_token=glov-secret%3Abox.codex.refresh", type: "application/x-www-form-urlencoded"), trust: ca)
        #expect(echoed.hasPrefix("HTTP/1.1 400") && echoed.hasSuffix("refresh_token=glov-secret:box.codex.refresh") && !echoed.contains("REAL"), "\(echoed)")
        await eventually { lines.withLock { $0.count } == 4 }
        failing.withLock { $0 = true }
        let unkept = try await SecretSubstitutionTests().exchange(proxy, host: "auth.openai.com", post("code=c4", type: "application/x-www-form-urlencoded"), trust: ca)
        #expect(unkept.hasPrefix("HTTP/1.1 502") && !unkept.contains("REAL"), "\(unkept)")

        await eventually { lines.withLock { $0.count } == 5 }
        let log = lines.withLock { $0 }
        #expect(log.first?.contains("POST /oauth/token 200") == true && log.first?.hasSuffix("secrets=box.codex.access,box.codex.refresh") == true, "\(log)")
        #expect(log.last?.hasSuffix("(token not kept)") == true, "\(log)")
        #expect(!log.joined().contains("REAL"))
    }
}
