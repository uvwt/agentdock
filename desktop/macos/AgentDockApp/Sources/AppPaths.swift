import Foundation

struct AppPaths {
    let home: URL
    let appBundle: URL

    init(
        home: URL = FileManager.default.homeDirectoryForCurrentUser,
        appBundle: URL = Bundle.main.bundleURL
    ) {
        self.home = home
        self.appBundle = appBundle
    }

    var binary: URL { appBundle.appendingPathComponent("Contents/Helpers/agentdock") }
    var legacyBundledCloudflared: URL { appBundle.appendingPathComponent("Contents/Helpers/cloudflared") }
    var coreSkillBundle: URL { appBundle.appendingPathComponent("Contents/Resources/core-skills") }
    var appSupport: URL { home.appendingPathComponent("Library/Application Support/AgentDock") }
    var environment: URL { appSupport.appendingPathComponent("agentdock.env") }
    var tunnelEnvironment: URL { appSupport.appendingPathComponent("cloudflared.env") }
    var tunnelTokenStore: URL { appSupport.appendingPathComponent("cloudflare-tunnel-token") }
    var quickTunnelURL: URL { appSupport.appendingPathComponent("quick-tunnel-url.txt") }
    var updateResult: URL { appSupport.appendingPathComponent("update-result.json") }
    var updateServiceState: URL { appSupport.appendingPathComponent("update-services.json") }
    var updateHandoff: URL { appSupport.appendingPathComponent("update-handoff.json") }
    var updateTransaction: URL { appSupport.appendingPathComponent("update/transaction.json") }
    var updateTerminalResult: URL { appSupport.appendingPathComponent("update/result.json") }
    var updateLog: URL { appSupport.appendingPathComponent("update.log") }
    var logs: URL { home.appendingPathComponent("Library/Logs/AgentDock") }
    var workDirectory: URL { home.appendingPathComponent("AgentDock") }
    var stateDirectory: URL { home.appendingPathComponent(".agentdock") }
    var nexusDeviceIdentity: URL {
        stateDirectory.appendingPathComponent("nexus").appendingPathComponent("device.json")
    }
}

enum MCPAppsMode: String, CaseIterable {
    case full
    case compact
    case off
}

struct ServiceConfiguration: Equatable {
    static let editableKeys = [
        "AGENTDOCK_PORT",
        "AGENTDOCK_LOG_LEVEL",
        "AGENTDOCK_MCP_APPS_MODE",
        "AGENTDOCK_BROWSER_ENABLED",
        "AGENTDOCK_BROWSER_CDP_URL",
        "AGENTDOCK_BROWSER_REUSE_EXISTING_CDP",
        "AGENTDOCK_ACP_ENABLED",
        "AGENTDOCK_ACP_PROFILES_JSON",
        "AGENTDOCK_ACP_DEFAULT_PROFILE",
        "AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS",
    ]
    // 与 Core 的 ACP 最大并发取值保持一致（internal/config: DefaultACPMaxPrompts / MinACPMaxPrompts / MaxACPMaxPrompts）。
    static let defaultACPMaxConcurrentPrompts = 5
    static let acpMaxConcurrentPromptsRange = 1...10
    // 旧配置键只用于读取迁移或已停止使用；新版保存时统一清除，避免继续形成双写状态。
    static let removableLegacyKeys: Set<String> = [
        "AGENTDOCK_MCP_APPS_ENABLED",
        "AGENTDOCK_ACP_ALLOWED_ROOTS",
        "AGENTDOCK_ACP_AGENT",
        "AGENTDOCK_ACP_COMMAND",
        "AGENTDOCK_ACP_ARGS_JSON",
        "AGENTDOCK_ACP_ENV_FROM_ENV_JSON",
        "AGENTDOCK_NEXUS_ENDPOINT",
        "AGENTDOCK_NEXUS_TOKEN",
    ]

    let host: String
    let port: Int
    let publicURL: String?
    let authToken: String
    let oauthPassword: String
    let logLevel: String
    let mcpAppsMode: MCPAppsMode
    let browserEnabled: Bool
    let browserCDPURL: String
    let browserReuseExistingCDP: Bool
    let acpEnabled: Bool
    let acpProfiles: [ACPProfileConfiguration]
    let acpDefaultProfile: String
    // nil 表示环境文件没有写入该键：保持不动，由 Core 使用默认值。
    let acpMaxConcurrentPrompts: Int?

    var healthHost: String {
        switch host {
        case "0.0.0.0", "": return "127.0.0.1"
        case "::", "[::]": return "::1"
        default: return host
        }
    }

    var localMCPURL: URL? { endpoint(path: "/mcp") }
    var healthURL: URL? { endpoint(path: "/healthz") }

    var publicMCPURL: URL? {
        guard let publicURL, !publicURL.isEmpty else { return nil }
        return URL(string: publicURL.trimmingCharacters(in: CharacterSet(charactersIn: "/")) + "/mcp")
    }

    private func endpoint(path: String) -> URL? {
        var components = URLComponents()
        components.scheme = "http"
        components.host = healthHost
        components.port = port
        components.path = path
        return components.url
    }

    static func load(from path: URL) -> ServiceConfiguration? {
        guard let environment = try? ManagedEnvironment.load(from: path) else { return nil }
        let values = environment.values
        let host = values["AGENTDOCK_HOST"] ?? "127.0.0.1"
        guard let port = Int(values["AGENTDOCK_PORT"] ?? "8765"), (1...65535).contains(port) else { return nil }
        let publicURL = values["AGENTDOCK_SERVER_URL"].flatMap { $0.isEmpty ? nil : $0 }
        let acpEnabled = parseBool(values["AGENTDOCK_ACP_ENABLED"])
        guard let mcpAppsMode = parseMCPAppsMode(values) else { return nil }
        guard var acpProfiles = try? ACPDesktopConfiguration.decodeProfiles(values["AGENTDOCK_ACP_PROFILES_JSON"]) else {
            return nil
        }
        var acpDefaultProfile = values["AGENTDOCK_ACP_DEFAULT_PROFILE"]?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if acpProfiles.isEmpty {
            // 旧单 ACP 环境变量只在读取边界迁移；新版保存后会删除这些旧键。
            guard let legacyAgent = ACPAgentPreset.parse(values["AGENTDOCK_ACP_AGENT"] ?? "codex") else {
                return nil
            }
            acpProfiles = [ACPProfileConfiguration(
                id: legacyAgent.rawValue,
                kind: legacyAgent,
                command: values["AGENTDOCK_ACP_COMMAND"] ?? "",
                args: decodeStringArray(values["AGENTDOCK_ACP_ARGS_JSON"]),
                envFromEnv: decodeStringMap(values["AGENTDOCK_ACP_ENV_FROM_ENV_JSON"]),
                // 旧单 ACP 没有 Profile 级开关；迁移后保持“已配置”，只由全局开关控制是否启用。
                enabled: true
            )]
            acpDefaultProfile = legacyAgent.rawValue
        } else if acpDefaultProfile.isEmpty {
            acpDefaultProfile = acpProfiles.first(where: \.enabled)?.id ?? acpProfiles[0].id
        }
        guard acpProfiles.contains(where: { $0.id == acpDefaultProfile }) else {
            return nil
        }
        // 显式写入的非法并发上限与 Core 启动校验一致，视为配置无效。
        var acpMaxConcurrentPrompts: Int?
        if let raw = values["AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS"]?.trimmingCharacters(in: .whitespacesAndNewlines),
           !raw.isEmpty {
            guard let parsed = Int(raw), acpMaxConcurrentPromptsRange.contains(parsed) else {
                return nil
            }
            acpMaxConcurrentPrompts = parsed
        }
        return ServiceConfiguration(
            host: host,
            port: port,
            publicURL: publicURL,
            authToken: values["AGENTDOCK_AUTH_TOKEN"] ?? "",
            oauthPassword: values["AGENTDOCK_OAUTH_PASSWORD"] ?? "",
            logLevel: normalizedLogLevel(values["AGENTDOCK_LOG_LEVEL"] ?? "info"),
            mcpAppsMode: mcpAppsMode,
            browserEnabled: parseBool(values["AGENTDOCK_BROWSER_ENABLED"]),
            browserCDPURL: values["AGENTDOCK_BROWSER_CDP_URL"] ?? "",
            browserReuseExistingCDP: parseBool(values["AGENTDOCK_BROWSER_REUSE_EXISTING_CDP"]),
            acpEnabled: acpEnabled,
            acpProfiles: acpProfiles,
            acpDefaultProfile: acpDefaultProfile,
            acpMaxConcurrentPrompts: acpMaxConcurrentPrompts
        )
    }

    static func normalizedLogLevel(_ raw: String) -> String {
        let value = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return value == "warning" ? "warn" : (value.isEmpty ? "info" : value)
    }

    private static func parseMCPAppsMode(_ values: [String: String]) -> MCPAppsMode? {
        if let raw = values["AGENTDOCK_MCP_APPS_MODE"]?.trimmingCharacters(in: .whitespacesAndNewlines),
           !raw.isEmpty {
            return MCPAppsMode(rawValue: raw.lowercased())
        }
        return parseBool(values["AGENTDOCK_MCP_APPS_ENABLED"], defaultValue: true) ? .full : .off
    }

    private static func decodeStringArray(_ raw: String?) -> [String] {
        guard let raw, let data = raw.data(using: .utf8),
              let values = try? JSONDecoder().decode([String].self, from: data) else {
            return []
        }
        return values
    }

    private static func decodeStringMap(_ raw: String?) -> [String: String]? {
        guard let raw, let data = raw.data(using: .utf8),
              let values = try? JSONDecoder().decode([String: String].self, from: data),
              !values.isEmpty else {
            return nil
        }
        return values
    }

    private static func parseBool(_ raw: String?, defaultValue: Bool = false) -> Bool {
        switch raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() {
        case "1", "true", "yes", "on": return true
        case "0", "false", "no", "off": return false
        default: return defaultValue
        }
    }
}

typealias RuntimeConfiguration = ServiceConfiguration

struct NexusDeviceStatus {
    let paired: Bool
    let endpoint: String
    let nodeID: String
    let deviceTokenStored: Bool
    let error: String?

    static func load(from path: URL) -> NexusDeviceStatus {
        guard FileManager.default.fileExists(atPath: path.path) else {
            return NexusDeviceStatus(paired: false, endpoint: "", nodeID: "", deviceTokenStored: false, error: nil)
        }
        do {
            let identity = try JSONDecoder().decode(NexusDeviceIdentity.self, from: Data(contentsOf: path))
            guard !identity.endpoint.isEmpty, !identity.nodeID.isEmpty,
                  !identity.deviceID.isEmpty, !identity.deviceToken.isEmpty else {
                throw ValidationError(L10n.text("Device identity file is invalid. Pair again."))
            }
            return NexusDeviceStatus(
                paired: true,
                endpoint: identity.endpoint,
                nodeID: identity.nodeID,
                deviceTokenStored: true,
                error: nil
            )
        } catch {
            return NexusDeviceStatus(
                paired: false,
                endpoint: "",
                nodeID: "",
                deviceTokenStored: false,
                error: L10n.format("Unable to read device identity: %@", error.localizedDescription)
            )
        }
    }
}

private struct NexusDeviceIdentity: Decodable {
    let endpoint: String
    let nodeID: String
    let deviceID: String
    let deviceToken: String

    private enum CodingKeys: String, CodingKey {
        case endpoint
        case nodeID = "node_id"
        case deviceID = "device_id"
        case deviceToken = "device_token"
    }
}
