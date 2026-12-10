import AppKit
import DetentRunnerMenuCore
import Foundation

@MainActor
final class RunnerMenuAppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    private let controller: RunnerMenuController
    private var statusItem: NSStatusItem!
    private var menu: NSMenu!
    private var pollTimer: Timer?
    private var currentPresentation: MenuPresentation

    private let runnerTitleItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let runnerSubtitleItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let statusLineItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let slotsLineItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let holdNoticeItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let acknowledgmentItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let primaryActionItem = NSMenuItem(title: "", action: #selector(handlePrimaryAction), keyEquivalent: "")
    private let refreshItem = NSMenuItem(title: "Refresh Now", action: #selector(handleRefresh), keyEquivalent: "r")
    private let quitItem = NSMenuItem(title: "Quit Detent Runner Menu", action: #selector(handleQuit), keyEquivalent: "q")

    override init() {
        let candidates = RunnerIdentityLoader.defaultCandidatePaths()
        let hubClient = HubClient()
        self.controller = RunnerMenuController(
            identityProvider: { try RunnerIdentityLoader.loadFirstAvailable(candidatePaths: candidates) },
            hubClient: hubClient
        )
        self.currentPresentation = controller.presentation()
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        menu = NSMenu()
        menu.delegate = self
        menu.autoenablesItems = false

        for item in [runnerTitleItem, runnerSubtitleItem, statusLineItem, slotsLineItem, holdNoticeItem, acknowledgmentItem] {
            item.isEnabled = false
        }
        primaryActionItem.target = self
        refreshItem.target = self
        quitItem.target = self

        menu.addItem(runnerTitleItem)
        menu.addItem(runnerSubtitleItem)
        menu.addItem(statusLineItem)
        menu.addItem(slotsLineItem)
        menu.addItem(holdNoticeItem)
        menu.addItem(acknowledgmentItem)
        menu.addItem(.separator())
        menu.addItem(primaryActionItem)
        menu.addItem(refreshItem)
        menu.addItem(.separator())
        menu.addItem(quitItem)

        statusItem.menu = menu
        apply(currentPresentation)

        Task {
            await performRefresh()
            scheduleNextPoll()
        }
    }

    func applicationWillTerminate(_ notification: Notification) {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    func menuWillOpen(_ menu: NSMenu) {
        Task {
            await performRefresh()
        }
    }

    @objc private func handlePrimaryAction() {
        Task {
            let updated = await controller.togglePauseResume()
            apply(updated)
        }
    }

    @objc private func handleRefresh() {
        Task {
            await performRefresh()
        }
    }

    @objc private func handleQuit() {
        NSApplication.shared.terminate(nil)
    }

    private func performRefresh() async {
        let updated = await controller.refresh()
        apply(updated)
    }

    private func scheduleNextPoll() {
        pollTimer?.invalidate()
        // Jittered 15s +/- 2s interval to avoid synchronized fleet polling spikes.
        let jitter = Double.random(in: -2.0...2.0)
        let interval = max(5.0, 15.0 + jitter)
        pollTimer = Timer.scheduledTimer(withTimeInterval: interval, repeats: false) { [weak self] _ in
            Task { @MainActor [weak self] in
                guard let self else { return }
                await self.performRefresh()
                self.scheduleNextPoll()
            }
        }
    }

    private func apply(_ presentation: MenuPresentation) {
        currentPresentation = presentation

        if let button = statusItem.button {
            button.image = icon(for: presentation.visualState)
            button.toolTip = "\(presentation.runnerTitle) — \(presentation.statusLine)"
            button.setAccessibilityLabel(presentation.accessibilityLabel)
        }

        runnerTitleItem.title = presentation.runnerTitle
        if let subtitle = presentation.runnerSubtitle, !subtitle.isEmpty {
            runnerSubtitleItem.title = subtitle
            runnerSubtitleItem.isHidden = false
        } else {
            runnerSubtitleItem.isHidden = true
        }

        statusLineItem.title = presentation.statusLine
        slotsLineItem.title = presentation.slotsLine

        if let hold = presentation.holdNotice, !hold.isEmpty {
            holdNoticeItem.title = hold
            holdNoticeItem.isHidden = false
        } else {
            holdNoticeItem.isHidden = true
        }

        if let ack = presentation.acknowledgmentLine, !ack.isEmpty {
            acknowledgmentItem.title = ack
            acknowledgmentItem.isHidden = false
        } else {
            acknowledgmentItem.isHidden = true
        }

        primaryActionItem.title = presentation.primaryAction.title
        primaryActionItem.isEnabled = presentation.primaryAction.isEnabled
    }

    private func icon(for state: RunnerVisualState) -> NSImage? {
        let symbolName: String
        let tintColor: NSColor
        switch state {
        case .available:
            symbolName = "checkmark.circle.fill"
            tintColor = .systemGreen
        case .busy:
            symbolName = "bolt.circle.fill"
            tintColor = .systemBlue
        case .paused:
            symbolName = "pause.circle.fill"
            tintColor = .systemOrange
        case .disconnected:
            symbolName = "exclamationmark.triangle.fill"
            tintColor = .systemRed
        }
        let palette = NSImage.SymbolConfiguration(paletteColors: [tintColor])
        let size = NSImage.SymbolConfiguration(pointSize: 15, weight: .regular)
        guard let base = NSImage(systemSymbolName: symbolName, accessibilityDescription: currentPresentation.accessibilityLabel) else {
            return nil
        }
        let configured = base.withSymbolConfiguration(size.applying(palette)) ?? base
        configured.isTemplate = false
        return configured
    }
}

MainActor.assumeIsolated {
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    let delegate = RunnerMenuAppDelegate()
    app.delegate = delegate
    app.run()
}
