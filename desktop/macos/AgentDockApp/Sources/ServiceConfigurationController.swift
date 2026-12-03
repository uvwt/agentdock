import Darwin
import Foundation

final class ServiceConfigurationController {
    private let service: ServiceController
    private let fileManager = FileManager.default

    init(service: ServiceController) {
        self.service = service
    }

    func apply(_ requested: EditableServiceSettings) async throws {
        let settings = try requested.validated()
        try await service.withLifecycleTransaction { lifecycle in
            try await self.applyWithinLifecycle(settings, lifecycle: lifecycle)
        }
    }

    private func applyWithinLifecycle(
        _ settings: EditableServiceSettings,
        lifecycle: ServiceController.LifecycleTransaction
    ) async throws {
        let environmentURL = service.paths.environment
        let originalData = try readPrivateRegularFile(environmentURL)
        let environment = try ManagedEnvironment.load(from: environmentURL)
        var replacements = [
            "AGENTDOCK_PORT": String(settings.port),
            "AGENTDOCK_LOG_LEVEL": settings.logLevel,
            "AGENTDOCK_MCP_APPS_MODE": settings.mcpAppsMode.rawValue,
            "AGENTDOCK_BROWSER_ENABLED": settings.browserEnabled ? "true" : "false",
            "AGENTDOCK_BROWSER_CDP_URL": settings.browserCDPURL,
            "AGENTDOCK_BROWSER_REUSE_EXISTING_CDP": settings.browserReuseExistingCDP ? "true" : "false",
            "AGENTDOCK_ACP_ENABLED": settings.acpEnabled ? "true" : "false",
            "AGENTDOCK_ACP_PROFILES_JSON": try ACPDesktopConfiguration.encodeProfiles(settings.acpProfiles),
            "AGENTDOCK_ACP_DEFAULT_PROFILE": settings.acpDefaultProfile,
        ]
        if let acpMaxConcurrentPrompts = settings.acpMaxConcurrentPrompts {
            replacements["AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS"] = String(acpMaxConcurrentPrompts)
        }
        let updatedData = try environment.dataByUpdating(replacements, removing: ServiceConfiguration.removableLegacyKeys)
        let wasLoaded = service.isLoaded()

        try await service.runInBackground {
            try self.writePrivateAtomically(updatedData, to: environmentURL)
        }
        guard wasLoaded else { return }

        do {
            _ = try await lifecycle.restart()
        } catch {
            let originalError = error
            do {
                try await service.runInBackground {
                    try self.writePrivateAtomically(originalData, to: environmentURL)
                }
                _ = try await lifecycle.restart()
            } catch {
                throw ValidationError(L10n.format(
                    "Failed to start the new configuration, and validation after restoring the old configuration also failed: %@",
                    error.localizedDescription
                ))
            }
            throw ValidationError(L10n.format(
                "Failed to start the new configuration; restored the previous configuration: %@",
                originalError.localizedDescription
            ))
        }
    }

    private func readPrivateRegularFile(_ url: URL) throws -> Data {
        let values = try url.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
        guard values.isRegularFile == true, values.isSymbolicLink != true else {
            throw ValidationError(L10n.text("AgentDock configuration must be a regular file, not a symbolic link."))
        }
        let attributes = try fileManager.attributesOfItem(atPath: url.path)
        if let owner = attributes[.ownerAccountID] as? NSNumber,
           owner.uint32Value != getuid() {
            throw ValidationError(L10n.text("AgentDock configuration file does not belong to the current user."))
        }
        if let permissions = attributes[.posixPermissions] as? NSNumber,
           permissions.intValue & 0o077 != 0 {
            throw ValidationError(L10n.text("AgentDock configuration file permissions are too broad. Restore them to 0600 first."))
        }
        return try Data(contentsOf: url)
    }

    private func writePrivateAtomically(_ data: Data, to url: URL) throws {
        let directory = url.deletingLastPathComponent()
        try fileManager.createDirectory(at: directory, withIntermediateDirectories: true)
        let temporary = directory.appendingPathComponent(".\(url.lastPathComponent).tmp.\(UUID().uuidString)")
        defer { try? fileManager.removeItem(at: temporary) }
        guard fileManager.createFile(
            atPath: temporary.path,
            contents: data,
            attributes: [.posixPermissions: 0o600]
        ) else {
            throw ValidationError(L10n.text("Unable to create the temporary AgentDock configuration file."))
        }
        try fileManager.setAttributes([.posixPermissions: 0o600], ofItemAtPath: temporary.path)
        if Darwin.rename(temporary.path, url.path) != 0 {
            throw ValidationError(L10n.format(
                "Unable to atomically replace AgentDock configuration: %@",
                String(cString: strerror(errno))
            ))
        }
    }
}
