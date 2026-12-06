// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// CV Gate: the macOS helper that posts cv's human-gate notifications
// (DESIGN.md §12, "Human gates"). A command-line program cannot post a
// notification with buttons or a click action; this app can.
//
//   cvgate://notify?gate=<id>  post a notification for an open gate.
//                              Proceed and Stop answer it; clicking it
//                              opens the gate on its page.
//
// Only the user may answer a gate. Agents must not use this app to do so.

import AppKit
import Foundation
import UserNotifications

let cvdBase = "http://" + (ProcessInfo.processInfo.environment["CV_MCP_ADDR"] ?? "127.0.0.1:18748")
let categoryID = "cv.gate"
let idleQuit: TimeInterval = 60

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

func fetchGate(_ id: String) async throws -> Gate {
    guard let url = URL(string: "\(cvdBase)/gates/\(id)/status.json") else { throw GateError.message("bad gate id") }
    let (data, resp) = try await URLSession.shared.data(from: url)
    guard (resp as? HTTPURLResponse)?.statusCode == 200 else {
        throw GateError.message("cvd does not know gate \(id)")
    }
    return try JSONDecoder().decode(Gate.self, from: data)
}

func describe(_ gate: Gate) -> String {
    var where_ = gate.rule
    if let job = gate.job_id, !job.isEmpty { where_ = "job \(job), \(gate.rule)" }
    return "“\(gate.prompt)” (\(where_))"
}

func answer(gateID: String, answer: String) async {
    guard answer == "proceed" || answer == "stop" else { return }
    do {
        var req = URLRequest(url: URL(string: "\(cvdBase)/gates/\(gateID)/answer")!)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["answer": answer, "via": "notification"])
        let (data, resp) = try await URLSession.shared.data(for: req)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard code == 200 else {
            let text = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            throw GateError.message("cvd refused the answer (HTTP \(code)): \(text)")
        }
        let gate = try? await fetchGate(gateID)
        await notice(answer == "proceed" ? "Proceeding" : "Stopped", gate.map(describe) ?? "")
    } catch {
        await notice("The gate was not answered", error.localizedDescription)
    }
}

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
            guard url.scheme == "cvgate", url.host == "notify",
                  let gate = URLComponents(url: url, resolvingAgainstBaseURL: false)?
                      .queryItems?.first(where: { $0.name == "gate" })?.value
            else { continue }
            Task { await notify(gateID: gate); self.touch() }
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

let app = NSApplication.shared
let delegate = Delegate()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
