import Foundation

struct EditableServiceSettings {
    let port: Int
    let logLevel: String
    let mcpAppsMode: MCPAppsMode
    let browserEnabled: Bool
    let browserCDPURL: String
    let browserReuseExistingCDP: Bool
    let acpEnabled: Bool
    let acpProfiles: [ACPProfileConfiguration]
    let acpDefaultProfile: String
    // nil 表示本次保存不触碰环境文件里的并发上限（保留用户手写值或 Core 默认值）。
    let acpMaxConcurrentPrompts: Int?

    init(
        port: Int,
        logLevel: String,
        mcpAppsMode: MCPAppsMode,
        browserEnabled: Bool,
        browserCDPURL: String,
        browserReuseExistingCDP: Bool,
        acpEnabled: Bool,
        acpProfiles: [ACPProfileConfiguration] = [],
        acpDefaultProfile: String = "",
        acpMaxConcurrentPrompts: Int? = nil
    ) {
        self.port = port
        self.logLevel = logLevel
        self.mcpAppsMode = mcpAppsMode
        self.browserEnabled = browserEnabled
        self.browserCDPURL = browserCDPURL
        self.browserReuseExistingCDP = browserReuseExistingCDP
        self.acpEnabled = acpEnabled
        self.acpProfiles = acpProfiles
        self.acpDefaultProfile = acpDefaultProfile
        self.acpMaxConcurrentPrompts = acpMaxConcurrentPrompts
    }

    func validated() throws -> EditableServiceSettings {
        try ServicePortValidation.validate(port)
        let normalizedLogLevel = ServiceConfiguration.normalizedLogLevel(logLevel)
        guard ["debug", "info", "warn", "error"].contains(normalizedLogLevel) else {
            throw ValidationError(L10n.text("Log level must be debug, info, warn, or error."))
        }

        if let acpMaxConcurrentPrompts,
           !ServiceConfiguration.acpMaxConcurrentPromptsRange.contains(acpMaxConcurrentPrompts) {
            throw ValidationError(L10n.text("Maximum concurrent Coding Agent tasks must be a whole number from 1 to 8."))
        }

        let browserCDPURL = try Self.normalizeBrowserCDPURL(browserCDPURL)
        if browserEnabled, browserCDPURL.isEmpty, !browserReuseExistingCDP, BrowserSupportController.detectExecutable() == nil {
            throw ValidationError(L10n.text("No supported Chrome, Chromium, or Microsoft Edge was detected and no external CDP is configured."))
        }

        return try validatedWithProfiles(normalizedLogLevel: normalizedLogLevel, browserCDPURL: browserCDPURL)
    }

    private func validatedWithProfiles(normalizedLogLevel: String, browserCDPURL: String) throws -> EditableServiceSettings {
        var seen = Set<String>()
        var profiles: [ACPProfileConfiguration] = []
        profiles.reserveCapacity(acpProfiles.count)

        for rawProfile in acpProfiles {
            var profile = rawProfile
            profile.id = profile.id.trimmingCharacters(in: .whitespacesAndNewlines)
            guard Self.validProfileID(profile.id) else {
                throw ValidationError(L10n.format("Invalid Coding Agent profile ID: %@", profile.id))
            }
            guard seen.insert(profile.id).inserted else {
                throw ValidationError(L10n.format("Duplicate Coding Agent profile ID: %@", profile.id))
            }
            if profile.kind == .custom {
                let displayName = profile.displayName?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
                profile.displayName = displayName.isEmpty ? profile.id : displayName
            } else {
                profile.displayName = nil
            }
            switch profile.kind {
            case .codex, .claude, .grok:
                guard profile.id == profile.kind.rawValue else {
                    throw ValidationError(L10n.format("Built-in Coding Agent %@ must use profile ID %@.", profile.kind.title, profile.kind.rawValue))
                }
            case .custom:
                guard !["codex", "claude", "grok"].contains(profile.id) else {
                    throw ValidationError(L10n.format("Custom Coding Agent profile ID %@ is reserved.", profile.id))
                }
            }

            if acpEnabled, profile.enabled {
                let resolution = profile.kind.resolveAdapter(
                    configuredCommand: profile.command,
                    configuredArguments: profile.args
                )
                guard resolution.available else {
                    throw ValidationError(L10n.format("%@ is unavailable: %@.", profile.id, profile.kind.missingAdapterMessage))
                }
                profile.command = resolution.command
                profile.args = resolution.arguments
            }
            profiles.append(profile)
        }

        let enabledProfiles = profiles.filter(\.enabled)
        if acpEnabled, enabledProfiles.isEmpty {
            throw ValidationError(L10n.text("Enable at least one Coding Agent profile."))
        }
        let defaultProfileID = acpDefaultProfile.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            ? enabledProfiles.first?.id ?? profiles.first?.id ?? ""
            : acpDefaultProfile.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let defaultProfile = profiles.first(where: { $0.id == defaultProfileID }),
              !acpEnabled || defaultProfile.enabled else {
            throw ValidationError(L10n.text("The default Coding Agent profile must reference an enabled profile."))
        }

        return EditableServiceSettings(
            port: port,
            logLevel: normalizedLogLevel,
            mcpAppsMode: mcpAppsMode,
            browserEnabled: browserEnabled,
            browserCDPURL: browserCDPURL,
            browserReuseExistingCDP: browserReuseExistingCDP,
            acpEnabled: acpEnabled,
            acpProfiles: profiles,
            acpDefaultProfile: defaultProfileID,
            acpMaxConcurrentPrompts: acpMaxConcurrentPrompts
        )
    }

    private static func validProfileID(_ value: String) -> Bool {
        guard !value.isEmpty, value.utf8.count <= 64 else { return false }
        return value.unicodeScalars.allSatisfy { scalar in
            let value = scalar.value
            return (65...90).contains(value)
                || (97...122).contains(value)
                || (48...57).contains(value)
                || value == 46
                || value == 95
                || value == 45
        }
    }

    private static func normalizeBrowserCDPURL(_ raw: String) throws -> String {
        let candidate = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !candidate.isEmpty else { return "" }
        guard let components = URLComponents(string: candidate),
              let scheme = components.scheme?.lowercased(),
              ["http", "https", "ws", "wss"].contains(scheme),
              components.host?.isEmpty == false else {
            throw ValidationError(L10n.text("Browser CDP address must be a valid HTTP(S) or WS(S) address."))
        }
        guard components.user == nil,
              components.password == nil,
              components.fragment == nil else {
            throw ValidationError(L10n.text("Browser CDP address cannot contain credentials or a fragment."))
        }
        return candidate
    }
}
