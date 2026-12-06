// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// CV Gate: the macOS helper for cv's human gates (DESIGN.md §12, "Human gates").
//
//   cv-gate enroll             make the owner's Secure Enclave key, which
//                              signs only after Touch ID, and print its
//                              public key (cv -gate-enroll pins it)
//   cvgate://notify?gate=<id>  post a notification for an open gate;
//                              clicking it opens the gate on its page
//   cvgate://answer?gate=<id>&answer=proceed|stop
//                              ask for Touch ID, then send the owner's
//                              signed answer to cvd
//
// The private key never leaves the Secure Enclave. Its blob, kept in
// Application Support, is useless without this Mac's Secure Enclave and
// the owner's finger.

import AppKit
import CryptoKit
import Foundation
import LocalAuthentication
import Security
import UserNotifications

let cvdBase = "http://" + (ProcessInfo.processInfo.environment["CV_MCP_ADDR"] ?? "127.0.0.1:18748")
let messageTag = "cv-gate-v1"
let categoryID = "cv.gate"
let idleQuit: TimeInterval = 60

var keyURL: URL {
    let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
    return support.appendingPathComponent("cv-gate", isDirectory: true).appendingPathComponent("owner-key")
}

struct Gate: Decodable {
    let id: String
    let job_id: String?
    let rule: String
    let prompt: String
    let state: String
    let page: String
}

enum GateError: LocalizedError {
    case message(String)
    var errorDescription: String? {
        switch self { case .message(let m): return m }
    }
}

// MARK: enroll

func enroll() throws {
    var cfErr: Unmanaged<CFError>?
    guard let access = SecAccessControlCreateWithFlags(
        kCFAllocatorDefault, kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
        [.privateKeyUsage, .biometryCurrentSet], &cfErr)
    else {
        throw cfErr!.takeRetainedValue() as Error
    }
    guard SecureEnclave.isAvailable else { throw GateError.message("this Mac has no Secure Enclave") }
    let key = try SecureEnclave.P256.Signing.PrivateKey(accessControl: access)
    let dir = keyURL.deletingLastPathComponent()
    try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    try key.dataRepresentation.write(to: keyURL, options: [.atomic])
    try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: keyURL.path)
    print(key.publicKey.pemRepresentation)
}

// MARK: cvd

func fetchGate(_ id: String) async throws -> Gate {
    guard let url = URL(string: "\(cvdBase)/gates/\(id)/status.json") else { throw GateError.message("bad gate id") }
    let (data, resp) = try await URLSession.shared.data(from: url)
    guard (resp as? HTTPURLResponse)?.statusCode == 200 else {
        throw GateError.message("cvd does not know gate \(id)")
    }
    return try JSONDecoder().decode(Gate.self, from: data)
}

func sendAnswer(_ gate: Gate, _ answer: String, _ signature: String) async throws {
    var req = URLRequest(url: URL(string: "\(cvdBase)/gates/\(gate.id)/answer")!)
    req.httpMethod = "POST"
    req.setValue("application/json", forHTTPHeaderField: "Content-Type")
    req.httpBody = try JSONSerialization.data(withJSONObject: ["answer": answer, "signature": signature])
    let (data, resp) = try await URLSession.shared.data(for: req)
    let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
    guard code == 200 else {
        let text = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        throw GateError.message("cvd refused the answer (HTTP \(code)): \(text)")
    }
}

// MARK: answer

func describe(_ gate: Gate) -> String {
    var where_ = gate.rule
    if let job = gate.job_id, !job.isEmpty { where_ = "job \(job), \(gate.rule)" }
    return "“\(gate.prompt)” (\(where_))"
}

func sign(_ gate: Gate, _ answer: String) async throws -> String {
    guard let blob = try? Data(contentsOf: keyURL) else {
        throw GateError.message("no owner key on this Mac: run cv -gate-enroll")
    }
    let ctx = LAContext()
    ctx.localizedFallbackTitle = "" // Touch ID only: a typed password could come from an agent
    let verb = answer == "proceed" ? "proceed with" : "stop at"
    let reason = "cv will \(verb) \(describe(gate))"
    try await ctx.evaluatePolicy(.deviceOwnerAuthenticationWithBiometrics, localizedReason: reason)
    let key = try SecureEnclave.P256.Signing.PrivateKey(dataRepresentation: blob, authenticationContext: ctx)
    let message = Data("\(messageTag)\n\(gate.id)\n\(answer)\n\(gate.prompt)".utf8)
    return try key.signature(for: message).derRepresentation.base64EncodedString()
}

func answer(gateID: String, answer: String) async {
    guard answer == "proceed" || answer == "stop" else { return }
    do {
        let gate = try await fetchGate(gateID)
        guard gate.state == "open" else {
            await notice("Gate already \(gate.state)", describe(gate))
            return
        }
        let signature = try await sign(gate, answer)
        try await sendAnswer(gate, answer, signature)
        await notice(answer == "proceed" ? "Proceeding" : "Stopped", describe(gate))
    } catch {
        await notice("The gate was not answered", error.localizedDescription)
    }
}

// MARK: notifications

func notice(_ title: String, _ body: String, gate: Gate? = nil) async {
    let center = UNUserNotificationCenter.current()
    _ = try? await center.requestAuthorization(options: [.alert, .sound])
    let content = UNMutableNotificationContent()
    content.title = title
    content.body = body
    if let gate {
        content.subtitle = gate.job_id.map { "cv job \($0) · \(gate.rule)" } ?? "cv · \(gate.rule)"
        content.categoryIdentifier = categoryID
        content.userInfo = ["gate": gate.id, "page": gate.page]
        content.sound = .default
        content.interruptionLevel = .timeSensitive
    }
    let id = gate.map { "gate-\($0.id)" } ?? UUID().uuidString
    try? await center.add(UNNotificationRequest(identifier: id, content: content, trigger: nil))
}

func notify(gateID: String) async {
    do {
        let gate = try await fetchGate(gateID)
        guard gate.state == "open" else { return }
        await notice("cv is waiting for you", gate.prompt, gate: gate)
    } catch {
        await notice("cv gate", error.localizedDescription)
    }
}

// MARK: app

final class Delegate: NSObject, NSApplicationDelegate, UNUserNotificationCenterDelegate {
    var quitTimer: Timer?

    func applicationWillFinishLaunching(_ notification: Notification) {
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        let proceed = UNNotificationAction(identifier: "proceed", title: "Proceed", options: [])
        let stop = UNNotificationAction(identifier: "stop", title: "Stop", options: [.destructive])
        center.setNotificationCategories([UNNotificationCategory(identifier: categoryID, actions: [proceed, stop], intentIdentifiers: [])])
    }

    func applicationDidFinishLaunching(_ notification: Notification) { touch() }

    // Quit once nothing has happened for a while; the system starts the
    // app again for a notification click or a cvgate:// URL.
    func touch() {
        quitTimer?.invalidate()
        quitTimer = Timer.scheduledTimer(withTimeInterval: idleQuit, repeats: false) { _ in NSApp.terminate(nil) }
    }

    func application(_ application: NSApplication, open urls: [URL]) {
        touch()
        for url in urls {
            guard url.scheme == "cvgate",
                  let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems,
                  let gate = items.first(where: { $0.name == "gate" })?.value
            else { continue }
            switch url.host {
            case "notify":
                Task { await notify(gateID: gate); self.touch() }
            case "answer":
                let a = items.first(where: { $0.name == "answer" })?.value ?? ""
                Task { await answer(gateID: gate, answer: a); self.touch() }
            default:
                continue
            }
        }
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification,
                                withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void) {
        completionHandler([.banner, .list, .sound])
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                withCompletionHandler completionHandler: @escaping () -> Void) {
        touch()
        let info = response.notification.request.content.userInfo
        let gate = info["gate"] as? String
        switch response.actionIdentifier {
        case "proceed", "stop":
            if let gate {
                let a = response.actionIdentifier
                Task { await answer(gateID: gate, answer: a); self.touch() }
            }
        case UNNotificationDefaultActionIdentifier:
            if let page = info["page"] as? String, let url = URL(string: page),
               url.scheme == "http", url.host == "127.0.0.1" || url.host == "localhost" {
                NSWorkspace.shared.open(url)
            }
        default:
            break
        }
        completionHandler()
    }
}

if CommandLine.arguments.count > 1 && CommandLine.arguments[1] == "enroll" {
    do {
        try enroll()
        exit(0)
    } catch {
        FileHandle.standardError.write(Data("cv-gate: \(error.localizedDescription)\n".utf8))
        exit(1)
    }
}

let app = NSApplication.shared
let delegate = Delegate()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
