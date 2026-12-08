// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

import Foundation
import CoreFoundation
import AppKit
import CryptoKit

// =============================================================================
//  FalconPulsar configuration backup format (.fpconfig)
//
//  Authoritative spec lives in console/internal/configbackup/backup.go.
//  The macOS/Windows/Linux implementations all produce + consume the same
//  binary envelope below; the v2 payload also includes asset-types, series
//  (with engineering+alarms inline), relationships, and annotations, and the
//  v3 payload adds the admin config-bundle (users/roles/tokens/layouts with
//  secrets).
// =============================================================================
//  Outer framing (binary):
//    [0..3]   Magic = "FPCF"                 (4 bytes)
//    [4]      Format version                 (1 byte; writes: 3, accepts: 1, 2, 3)
//    [5..20]  PBKDF2 salt                    (16 bytes)
//    [21..32] AES-GCM nonce/IV               (12 bytes)
//    [33..]   AES-256-GCM ciphertext of the zip payload
//    [last 16 bytes are the GCM auth tag, combined into Sealed by CryptoKit]
//
//  Key derivation:
//    key = PBKDF2-HMAC-SHA256(
//            password = "<admin_user>:<admin_password>",
//            salt     = <salt>,
//            iter     = 100_000,
//            keyLen   = 32)
//
//  Payload (zip archive):
//    manifest.json                 ← format + FP version + timestamp + source host
//    files/compose.yml
//    files/.env                    ← may contain secrets (encrypted)
//    files/gateway.yaml
//    api/roles.json                ← GET /api/v1/roles
//    api/users.json                ← GET /api/v1/users
//    api/asset-types.json          ← GET /api/v1/asset-types       (NEW in v2)
//    api/assets.json               ← GET /api/v1/assets
//    api/datasources.json          ← GET /api/v1/datasources
//    api/series.json               ← GET /api/v1/series?include_engineering=true&limit=100000   (NEW in v2)
//    api/mappings.json             ← GET /api/v1/mappings
//    api/relationships.json        ← GET /api/v1/relationships     (NEW in v2)
//    api/annotations.json          ← GET /api/v1/annotations       (NEW in v2)
//    api/config-bundle.json        ← GET /api/v1/admin/config-bundle (NEW in v3)
//                                     the complete-server secrets: user password
//                                     hashes+salts, MFA secrets, API-token
//                                     records, roles, and layout/favorite/label/
//                                     preference KV — applied first on import.
// =============================================================================
//  Format version compatibility:
//    v1: 5 sections (users, roles, datasources, mappings, assets). Import
//        still works.
//    v2: adds asset-types, series, relationships, annotations. Imports of v1
//        files succeed (the missing sections are skipped silently).
//    v3: adds config-bundle.json. On import it is applied first (restoring
//        users/roles/tokens/layouts verbatim, with secrets); the users+roles
//        REST sections are then skipped. A v3 file on a v1/v2-only client is
//        rejected at the version-byte check.
// =============================================================================

enum ConfigBackup {
    static let magic: [UInt8] = [0x46, 0x50, 0x43, 0x46]  // "FPCF"
    /// Version this build *writes*. Older versions are still accepted on read.
    ///
    /// v3 adds api/config-bundle.json — the admin-only "complete server"
    /// bundle from GET /api/v1/admin/config-bundle: user password hashes +
    /// salts, MFA secrets, API-token records, roles, and the canvas
    /// layout/favorite/label/preference KV. It is the ONLY source of the
    /// secrets a real "restore a server" needs, so a v3 restore rebuilds a
    /// server with the SAME passwords, tokens, MFA, and dashboards. The
    /// bundle is applied first on import; when present, the users+roles REST
    /// sections are skipped (the bundle already restored them verbatim, with
    /// secrets).
    static let formatVersion: UInt8 = 3
    /// Oldest format this build can decrypt and parse.
    static let minReadableFormatVersion: UInt8 = 1
    static let pbkdf2Iterations: UInt32 = 100_000
    static let saltLength = 16
    static let nonceLength = 12
    static let homeDir: String = "\(NSHomeDirectory())/falconpulsar"

    /// Core's base URL. The REST port comes from the stack's .env
    /// (FP_REST_PORT) so port-remapped installs still reach Core; 7433 is
    /// only the installer default, used when .env is missing or doesn't
    /// set the key.
    static var coreBaseURL: String { "http://localhost:\(envValue("FP_REST_PORT") ?? "7433")" }

    /// Reads one value out of the stack's .env. Returns nil when the file or
    /// key is missing. Last occurrence wins, matching docker compose's own
    /// env-file semantics (mirrors AppDelegate.envValue).
    private static func envValue(_ key: String) -> String? {
        guard let content = try? String(contentsOfFile: "\(homeDir)/.env", encoding: .utf8) else {
            return nil
        }
        var value: String?
        for line in content.components(separatedBy: "\n") {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            guard trimmed.hasPrefix("\(key)=") else { continue }
            let v = String(trimmed.dropFirst(key.count + 1)).trimmingCharacters(in: .whitespaces)
            if !v.isEmpty { value = v }
        }
        return value
    }

    struct AdminCredentials {
        let username: String
        let password: String
        let token: String
    }

    enum BackupError: Error, LocalizedError {
        case loginFailed(String)
        case notAdmin
        case apiError(String)
        case fileError(String)
        case encryptError(String)
        case decryptError(String)
        case zipError(String)
        case invalidFile(String)
        case containersNotRunning

        var errorDescription: String? {
            switch self {
            case .loginFailed(let m):   return "Login failed: \(m)"
            case .notAdmin:             return "This account is not an administrator. Ask your administrator for help."
            case .apiError(let m):      return "API error: \(m)"
            case .fileError(let m):     return "File error: \(m)"
            case .encryptError(let m):  return "Encryption error: \(m)"
            case .decryptError(let m):  return "Decryption error — wrong admin credentials or corrupted file: \(m)"
            case .zipError(let m):      return "Archive error: \(m)"
            case .invalidFile(let m):   return "Not a FalconPulsar backup file: \(m)"
            case .containersNotRunning: return "FalconPulsar Core must be running to export or import configuration."
            }
        }
    }

    // MARK: - Authentication + admin verification

    /// Validates credentials against Core (coreBaseURL) and verifies
    /// the user has the admin role. Returns an AdminCredentials with the auth
    /// token on success; throws BackupError otherwise.
    static func authenticateAsAdmin(username: String, password: String, baseURL: String? = nil) throws -> AdminCredentials {
        let endpoint = baseURL ?? coreBaseURL
        let loginURL = URL(string: "\(endpoint)/api/v1/auth/login")!
        var req = URLRequest(url: loginURL)
        req.httpMethod = "POST"
        req.addValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: [
            "username": username,
            "password": password
        ])
        // Remap login-endpoint failures to actionable messages. 401 = wrong credentials
        // (the most common case); other statuses mean Core is up but unhappy; a thrown
        // URLError typically means Core is not reachable at all.
        let data: Data
        let token: String?
        do {
            (data, token) = try syncRequest(req)
        } catch let BackupError.apiError(msg) {
            if msg == "HTTP 401" {
                throw BackupError.loginFailed("Incorrect username or password.")
            }
            if msg == "HTTP 403" {
                throw BackupError.loginFailed("Access denied.")
            }
            throw BackupError.loginFailed(
                "Cannot reach FalconPulsar Core (\(msg)). Check that the stack is running.")
        } catch {
            throw BackupError.loginFailed(
                "Cannot reach FalconPulsar Core at \(endpoint).")
        }
        guard let tokenString = token ?? (try? JSONSerialization.jsonObject(with: data)
                                    as? [String: Any])?["token"] as? String,
              !tokenString.isEmpty else {
            throw BackupError.loginFailed("No token returned by server.")
        }

        // Verify role
        let meURL = URL(string: "\(endpoint)/api/v1/auth/me")!
        var meReq = URLRequest(url: meURL)
        meReq.addValue("Bearer \(tokenString)", forHTTPHeaderField: "Authorization")
        let (meData, _) = try syncRequest(meReq)
        guard let meJson = try? JSONSerialization.jsonObject(with: meData) as? [String: Any],
              let role = meJson["role"] as? String ?? (meJson["roles"] as? [String])?.first else {
            throw BackupError.apiError("could not read user role")
        }
        guard role.lowercased() == "admin" else {
            throw BackupError.notAdmin
        }

        return AdminCredentials(username: username, password: password, token: tokenString)
    }

    private static func syncRequest(_ req: URLRequest) throws -> (Data, String?) {
        var result: Data?
        var error: Error?
        var token: String?
        let sem = DispatchSemaphore(value: 0)
        URLSession.shared.dataTask(with: req) { data, response, err in
            if let err = err { error = err }
            else if let http = response as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
                error = BackupError.apiError("HTTP \(http.statusCode)")
            }
            else {
                result = data ?? Data()
                if let d = data,
                   let j = try? JSONSerialization.jsonObject(with: d) as? [String: Any] {
                    token = j["token"] as? String
                }
            }
            sem.signal()
        }.resume()
        _ = sem.wait(timeout: .now() + 15)
        if let e = error { throw e }
        return (result ?? Data(), token)
    }

    /// Number of model items the last importBackup could not restore (a
    /// datasource/mapping/etc. the server rejected). Reset at the start of each
    /// import; read by the caller to warn instead of reporting a silent success.
    static var lastImportErrorCount = 0

    /// What the last export could NOT capture, one line per missing section or
    /// store. Reset at the start of each export; read by the caller to warn
    /// instead of reporting a clean success. A backup that is silently missing
    /// every datasource restores without complaint and produces an empty plant,
    /// so an incomplete file must never be presented as a finished one.
    static var lastExportProblems: [String] = []

    /// Fire a request and return the HTTP status (0 on transport failure).
    /// Used by import to detect a rejected item without the throw/try? dance —
    /// previously every failure was swallowed by `_ = try? syncRequest(req)`.
    private static func requestStatus(_ req: URLRequest) -> Int {
        return requestResult(req).status
    }

    /// The same, with the answer's body: Core says an account is already
    /// there with 400 and a sentence, not with 409.
    private static func requestResult(_ req: URLRequest) -> (status: Int, body: String) {
        var status = 0
        var body = ""
        let sem = DispatchSemaphore(value: 0)
        URLSession.shared.dataTask(with: req) { data, response, _ in
            if let http = response as? HTTPURLResponse { status = http.statusCode }
            if let data = data { body = String(data: data, encoding: .utf8) ?? "" }
            sem.signal()
        }.resume()
        _ = sem.wait(timeout: .now() + 15)
        return (status, body)
    }

    /// Accounts the last import had to create again without their passwords
    /// (the backup held none, or Core refused the part that holds them).
    /// Nobody can sign in to one until an administrator gives it a new
    /// password. Reset at the start of each import.
    static var lastImportUsersNeedingPassword: [String] = []

    /// A user from users.json, made ready for POST /api/v1/users. That route
    /// is only used when the backup's complete bundle (the part with the
    /// password hashes) is missing or was refused. The list never carries a
    /// password and Core refuses an account without one, so every user used
    /// to fail here.
    ///
    /// The account gets a random password that is shown and stored nowhere,
    /// and is marked to change it: the name, e-mail address and full name
    /// come back, and nobody can sign in until an administrator sets a new
    /// password. A known or shared default would be an open door instead.
    static func userForCreate(_ item: [String: Any]) -> [String: Any] {
        var out = item
        var bytes = [UInt8](repeating: 0, count: 24)
        guard SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes) == errSecSuccess else {
            // No password: Core refuses the account, which is the safe outcome.
            out.removeValue(forKey: "password")
            return out
        }
        out["password"] = Data(bytes).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
        out["must_change_password"] = true
        return out
    }

    /// What one user's create came to: made, already there, or refused.
    enum UserCreateOutcome { case created, alreadyThere, refused }

    static func userCreateOutcome(status: Int, body: String) -> UserCreateOutcome {
        if (200..<300).contains(status) { return .created }
        if status == 409 || body.contains("Username already exists") { return .alreadyThere }
        return .refused
    }

    /// True when the status is a failure worth surfacing (not 2xx, not a 409
    /// "already exists" which restore treats as a benign skip).
    private static func isImportFailure(_ status: Int) -> Bool {
        return (status < 200 || status >= 300) && status != 409
    }

    // MARK: - PBKDF2 + AES-GCM

    static func deriveKey(username: String, password: String, salt: Data) throws -> SymmetricKey {
        let passphrase = "\(username):\(password)"
        guard var passData = passphrase.data(using: .utf8) else {
            throw BackupError.encryptError("invalid password encoding")
        }
        var derived = Data(count: 32)
        let status = derived.withUnsafeMutableBytes { derivedPtr in
            salt.withUnsafeBytes { saltPtr in
                passData.withUnsafeBytes { passPtr in
                    CCKeyDerivationPBKDF(
                        CCPBKDFAlgorithm(kCCPBKDF2),
                        passPtr.baseAddress, passData.count,
                        saltPtr.baseAddress, salt.count,
                        CCPseudoRandomAlgorithm(kCCPRFHmacAlgSHA256),
                        pbkdf2Iterations,
                        derivedPtr.baseAddress?.assumingMemoryBound(to: UInt8.self),
                        32)
                }
            }
        }
        // Best-effort wipe of the cleartext passphrase buffer. Swift's
        // String storage is reference-counted and we can't reach it, but
        // the Data we built is ours to clear.
        passData.withUnsafeMutableBytes { ptr in
            if let base = ptr.baseAddress {
                memset_s(base, ptr.count, 0, ptr.count)
            }
        }
        guard status == 0 else {
            throw BackupError.encryptError("PBKDF2 failed (\(status))")
        }
        return SymmetricKey(data: derived)
    }

    static func encrypt(_ plaintext: Data, username: String, password: String) throws -> Data {
        var salt = Data(count: saltLength)
        _ = salt.withUnsafeMutableBytes { SecRandomCopyBytes(kSecRandomDefault, saltLength, $0.baseAddress!) }
        let key = try deriveKey(username: username, password: password, salt: salt)
        let sealed = try AES.GCM.seal(plaintext, using: key)
        guard let nonceData = sealed.nonce.withUnsafeBytes({ Data($0) }) as Data? else {
            throw BackupError.encryptError("nonce encoding failed")
        }
        var out = Data()
        out.append(contentsOf: magic)
        out.append(formatVersion)
        out.append(salt)
        out.append(nonceData)
        out.append(sealed.ciphertext)
        out.append(sealed.tag)
        return out
    }

    static func decrypt(_ data: Data, username: String, password: String) throws -> Data {
        guard data.count > 4 + 1 + saltLength + nonceLength + 16 else {
            throw BackupError.invalidFile("file too short")
        }
        // Magic
        guard Array(data.prefix(4)) == magic else {
            throw BackupError.invalidFile("magic bytes mismatch")
        }
        // Accept any version we know how to read. The version byte is
        // authenticated by the GCM tag below, so a tampered value would fail
        // decryption anyway.
        let v = data[4]
        guard v >= Self.minReadableFormatVersion && v <= Self.formatVersion else {
            throw BackupError.invalidFile(
                "unsupported format version \(v) (this client supports v\(Self.minReadableFormatVersion)–v\(Self.formatVersion))")
        }
        let salt  = data.subdata(in: 5..<5+saltLength)
        let nonce = data.subdata(in: 5+saltLength..<5+saltLength+nonceLength)
        let bodyStart = 5 + saltLength + nonceLength
        let tagStart = data.count - 16
        let ciphertext = data.subdata(in: bodyStart..<tagStart)
        let tag = data.subdata(in: tagStart..<data.count)

        let key = try deriveKey(username: username, password: password, salt: salt)
        let gcmNonce = try AES.GCM.Nonce(data: nonce)
        let sealed = try AES.GCM.SealedBox(nonce: gcmNonce, ciphertext: ciphertext, tag: tag)
        return try AES.GCM.open(sealed, using: key)
    }

    // MARK: - Zip via system `/usr/bin/zip` / `/usr/bin/unzip`

    static func zipDirectory(at path: String, to zipPath: String) throws {
        let task = Process()
        task.launchPath = "/usr/bin/zip"
        task.arguments = ["-r", "-q", zipPath, "."]
        task.currentDirectoryPath = path
        try task.run()
        task.waitUntilExit()
        if task.terminationStatus != 0 {
            throw BackupError.zipError("zip exited \(task.terminationStatus)")
        }
    }

    static func unzipArchive(at zipPath: String, to directory: String) throws {
        try FileManager.default.createDirectory(atPath: directory, withIntermediateDirectories: true)
        let task = Process()
        task.launchPath = "/usr/bin/unzip"
        task.arguments = ["-q", "-o", zipPath, "-d", directory]
        try task.run()
        task.waitUntilExit()
        if task.terminationStatus != 0 {
            throw BackupError.zipError("unzip exited \(task.terminationStatus)")
        }
    }

    // MARK: - AI configuration stores

    /// The stack's data directories, resolved from .env with the same defaults
    /// compose.yml uses. FP_*_DATA_DIR are supported relocations, so reading a
    /// hardcoded ~/falconpulsar/ai-gateway-data finds nothing at all on a
    /// relocated install.
    struct StackDirs {
        let gateway: String
        let engine: String
        let copilot: String
    }

    static func stackDirs() -> StackDirs {
        let coreDir = envValue("FP_DATA_DIR") ?? "\(homeDir)/data"
        let base = (coreDir as NSString).deletingLastPathComponent
        return StackDirs(
            gateway: envValue("FP_GATEWAY_DATA_DIR") ?? "\(base)/ai-gateway-data",
            engine:  envValue("FP_ENGINE_DATA_DIR")  ?? "\(base)/ai-engine-data",
            copilot: envValue("FP_COPILOT_DATA_DIR") ?? "\(base)/copilot-data")
    }

    /// How SQLite is driven inside the owning container: the gateway image
    /// carries python, the two node services carry node's built-in sqlite.
    enum StoreRuntime {
        case python
        case node
    }

    /// One SQLite file holding CONFIGURATION rather than history — the things
    /// an operator expects to survive a rebuild. Deliberately narrower than a
    /// data backup: conversations, user memory, replay and outbox are history.
    struct ConfigStore {
        let container: String     // docker container that owns the writes
        let hostDir: String       // host directory the container's data volume maps to
        let containerDir: String  // where that volume lands inside the container
        let rel: String           // path of the db relative to both
        let runtime: StoreRuntime
    }

    static func configStores(_ dirs: StackDirs) -> [ConfigStore] {
        return [
            // providers, models, API keys, gateway settings
            ConfigStore(container: "falconpulsar-ai-gateway", hostDir: dirs.gateway,
                        containerDir: "/app/data", rel: "ai_config.db", runtime: .python),
            // semantic registry + terminology packs — declared by hand, expensive to lose
            ConfigStore(container: "falconpulsar-ai-gateway", hostDir: dirs.gateway,
                        containerDir: "/app/data", rel: "ssr.db", runtime: .python),
            // user-authored knowledge documents
            ConfigStore(container: "falconpulsar-ai-gateway", hostDir: dirs.gateway,
                        containerDir: "/app/data", rel: "knowledge.db", runtime: .python),
            // Watches are authored by a person and say what the plant should keep
            // an eye on — configuration, not history, even though the same file
            // also holds each watch's last stored snapshot.
            ConfigStore(container: "falconpulsar-ai-gateway", hostDir: dirs.gateway,
                        containerDir: "/app/data", rel: "watches.db", runtime: .python),
            // agents, specs, reports, notification channels, schedules
            ConfigStore(container: "falconpulsar-ai-engine", hostDir: dirs.engine,
                        containerDir: "/data", rel: "db/fp-agentics.db", runtime: .node),
            ConfigStore(container: "falconpulsar-copilot", hostDir: dirs.copilot,
                        containerDir: "/data", rel: "command-center.db", runtime: .node),
        ]
    }

    /// Archive entry for a store: "files/" + its path relative to the data
    /// directory with "/" replaced by "_", so db/fp-agentics.db lands as
    /// files/db_fp-agentics.db. Shared with the Go and Windows implementations
    /// — an archive written by one must import in the others.
    static func storeEntryName(_ rel: String) -> String {
        return "files/" + rel.replacingOccurrences(of: "/", with: "_")
    }

    /// Outcome of one store snapshot. `absent` means the store is not part of
    /// this install, which is not a problem; `failed` means it exists and could
    /// not be captured, which is a hole in the backup.
    enum SnapshotResult {
        case captured(Data)
        case absent
        case failed(String)
    }

    /// Returns a consistent copy of one store's bytes.
    ///
    /// This must go through VACUUM INTO inside the owning container, never a
    /// host-side file read: every one of these databases is opened WAL, so
    /// recent commits can live entirely in the -wal sidecar. Reading the main
    /// file alone yields a database that is missing them — or, mid-checkpoint,
    /// one that is internally inconsistent.
    static func snapshotConfigStore(_ store: ConfigStore) -> SnapshotResult {
        let fm = FileManager.default
        guard !store.hostDir.isEmpty,
              fm.fileExists(atPath: "\(store.hostDir)/\(store.rel)") else {
            return .absent
        }
        guard containerRunning(store.container) else {
            return .failed(
                "\(store.container) is not running, so it cannot be snapshotted consistently")
        }

        // VACUUM INTO refuses to overwrite, so the destination must not exist.
        // Write beside the source (inside the volume) and read it back out.
        let tmpRel = "\(store.rel).fpconfig-snapshot"
        let tmpHost = "\(store.hostDir)/\(tmpRel)"
        try? fm.removeItem(atPath: tmpHost)
        defer { try? fm.removeItem(atPath: tmpHost) }

        let run = docker(["exec", store.container] + vacuumArgv(store, src: store.rel, dst: tmpRel))
        guard run.status == 0 else {
            return .failed(run.output.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: tmpHost)) else {
            return .failed("the snapshot could not be read back from \(store.hostDir)")
        }
        return .captured(data)
    }

    /// The in-container command that snapshots `src` into `dst`, both relative
    /// to the store's data directory.
    private static func vacuumArgv(_ store: ConfigStore, src: String, dst: String) -> [String] {
        let source = quoteLiteral("\(store.containerDir)/\(src)")
        let target = quoteSQL("\(store.containerDir)/\(dst)")
        switch store.runtime {
        case .python:
            return ["python", "-c",
                    "import sqlite3; sqlite3.connect(\(source)).execute(\"VACUUM INTO \(target)\")"]
        case .node:
            return ["node", "-e",
                    "const {DatabaseSync}=require('node:sqlite'); new DatabaseSync(\(source)).exec(\"VACUUM INTO \(target)\")"]
        }
    }

    /// Renders a path as a double-quoted string literal for the python / node
    /// one-liners.
    private static func quoteLiteral(_ p: String) -> String {
        let escaped = p.replacingOccurrences(of: "\\", with: "\\\\")
                       .replacingOccurrences(of: "\"", with: "\\\"")
        return "\"\(escaped)\""
    }

    /// Renders a path as a single-quoted SQL string literal.
    private static func quoteSQL(_ p: String) -> String {
        return "'" + p.replacingOccurrences(of: "'", with: "''") + "'"
    }

    private static func containerRunning(_ container: String) -> Bool {
        let run = docker(["inspect", "-f", "{{.State.Running}}", container])
        return run.status == 0
            && run.output.trimmingCharacters(in: .whitespacesAndNewlines) == "true"
    }

    /// Runs `docker <args>` in argv form — no shell in the middle, so container
    /// names and paths pass through verbatim — and returns its status plus
    /// combined stdout+stderr.
    private static func docker(_ args: [String]) -> (status: Int32, output: String) {
        return dockerIO(args)
    }

    /// `docker <args>` with a file fed to its standard input and/or its
    /// standard output written to a file, byte for byte (a database dump is
    /// binary: it must never pass through a String). `output` is then what
    /// the command wrote to standard error.
    private static func dockerIO(_ args: [String], stdinPath: String? = nil,
                                 stdoutPath: String? = nil) -> (status: Int32, output: String) {
        return dockerRunner(args, stdinPath, stdoutPath)
    }

    /// How `docker <args>` is run. Replaced in tests, which have no Docker.
    static var dockerRunner: (_ args: [String], _ stdinPath: String?, _ stdoutPath: String?)
        -> (status: Int32, output: String) = ConfigBackup.runDocker

    private static func runDocker(_ args: [String], _ stdinPath: String?,
                                  _ stdoutPath: String?) -> (status: Int32, output: String) {
        // Same resolution order as AppDelegate.dockerPath() and the Go side; a
        // menu-bar app inherits launchd's PATH, which has none of these on it.
        var launchPath = "/usr/bin/env"
        var argv = ["docker"] + args
        for candidate in ["/usr/local/bin/docker",
                          "/opt/homebrew/bin/docker",
                          "/Applications/Docker.app/Contents/Resources/bin/docker",
                          "/usr/bin/docker"]
            where FileManager.default.isExecutableFile(atPath: candidate) {
            launchPath = candidate
            argv = args
            break
        }

        let task = Process()
        let pipe = Pipe()
        task.standardOutput = pipe
        task.standardError = pipe
        if let stdoutPath = stdoutPath {
            FileManager.default.createFile(atPath: stdoutPath, contents: nil)
            guard let out = FileHandle(forWritingAtPath: stdoutPath) else {
                return (-1, "could not write \(stdoutPath)")
            }
            task.standardOutput = out
        }
        if let stdinPath = stdinPath {
            guard let input = FileHandle(forReadingAtPath: stdinPath) else {
                return (-1, "could not read \(stdinPath)")
            }
            task.standardInput = input
        }
        task.executableURL = URL(fileURLWithPath: launchPath)
        task.arguments = argv
        var env = ProcessInfo.processInfo.environment
        env["PATH"] = "/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin:/opt/homebrew/bin:"
            + (env["PATH"] ?? "/usr/bin:/bin")
        task.environment = env
        do {
            try task.run()
        } catch {
            return (-1, "could not run docker: \(error.localizedDescription)")
        }
        // Drain before waiting, or a child that fills the pipe buffer deadlocks.
        let out = pipe.fileHandleForReading.readDataToEndOfFile()
        task.waitUntilExit()
        return (task.terminationStatus, String(data: out, encoding: .utf8) ?? "")
    }

    // MARK: - The services' records in the database
    //
    // The AI Engine and Command Center keep their records in the stack's
    // database, each in a schema of its own name. A configuration backup
    // carries one dump of those schemas, whole. Mirrors
    // console/internal/databackup/schemas.go: an archive written by one
    // implementation must import in the others.

    /// The dump's archive entry. manifest.database_schemas names what is in it.
    static let schemasEntry = "files/postgres-schemas.dump"
    private static let postgresContainer = "falconpulsar-postgres"
    private static let postgresDB = "falconpulsar"

    struct ServiceSchema {
        let schema: String        // also the login that owns it
        let container: String
        /// The SQLite files (archive entries) that held this record before
        /// it moved to the database.
        let legacyStores: [String]
    }

    /// A schema with no tables is never dumped. The AI Gateway's second
    /// schema, gateway_history (conversations, what it remembers about each
    /// person, proposals), is deliberately not here: it is history, and
    /// restoring a configuration must leave it alone.
    static let serviceSchemas: [ServiceSchema] = [
        ServiceSchema(schema: "gateway", container: "falconpulsar-ai-gateway",
                      legacyStores: ["files/ai_config.db", "files/ssr.db", "files/knowledge.db", "files/watches.db"]),
        ServiceSchema(schema: "engine", container: "falconpulsar-ai-engine", legacyStores: ["files/db_fp-agentics.db"]),
        ServiceSchema(schema: "copilot", container: "falconpulsar-copilot", legacyStores: ["files/command-center.db"]),
    ]

    /// What the last import renamed out of the way in the database (never
    /// dropped), for the caller to tell the operator.
    static var lastImportSetAside: [String] = []

    /// What the last import could not do with the records in the database,
    /// in words for the person. Each one is also counted in
    /// lastImportErrorCount.
    static var lastImportDatabaseProblems: [String] = []

    /// The words of an error without the "API error:" label BackupError puts
    /// in front, for a message that is shown inside another sentence.
    private static func plainMessage(_ error: Error) -> String {
        if case BackupError.apiError(let m) = error { return m }
        return error.localizedDescription
    }

    /// One statement (or several, as one transaction) as the database's
    /// administrator, on the socket inside the container.
    private static func psql(_ statement: String) -> (ok: Bool, out: String) {
        let run = docker(["exec", postgresContainer, "psql", "-X", "-q", "-At",
                          "-v", "ON_ERROR_STOP=1", "-d", postgresDB, "-c", statement])
        return (run.status == 0, run.output.trimmingCharacters(in: .whitespacesAndNewlines))
    }

    /// Dumps every service schema that holds a table into `path` and names
    /// them. An empty list means there was nothing to dump (no file is left).
    static func dumpServiceSchemas(to path: String) throws -> [String] {
        guard containerRunning(postgresContainer) else {
            throw BackupError.apiError("\(postgresContainer) is not running, so the records the AI Engine and Command Center keep in it cannot be exported")
        }
        var schemas: [String] = []
        for s in serviceSchemas {
            let n = psql("SELECT count(*) FROM pg_tables WHERE schemaname = '\(s.schema)'")
            guard n.ok else { throw BackupError.apiError(n.out) }
            if !n.out.isEmpty && n.out != "0" { schemas.append(s.schema) }
        }
        if schemas.isEmpty { return [] }
        let run = dockerIO(["exec", postgresContainer, "pg_dump", "--format=custom", "--dbname=\(postgresDB)",
                             "--exclude-table-data=engine.catalog_*"]
                           + schemas.map { "--schema=\($0)" }, stdoutPath: path)
        guard run.status == 0 else {
            try? FileManager.default.removeItem(atPath: path)
            throw BackupError.apiError("dump: " + run.output.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        return schemas
    }

    /// Renames a service's schema out of the way and puts an empty one, owned
    /// by the same login, in its place. Returns the new name of what was set
    /// aside, or nil when the schema held no table (it is left as it is).
    static func setServiceSchemaAside(_ schema: String) throws -> String? {
        guard serviceSchemas.contains(where: { $0.schema == schema }) else {
            throw BackupError.apiError("\"\(schema)\" is not a service schema")
        }
        let exists = psql("SELECT 1 FROM pg_namespace WHERE nspname = '\(schema)'")
        guard exists.ok else { throw BackupError.apiError(exists.out) }
        if exists.out != "1" {
            let made = psql("CREATE SCHEMA \(schema) AUTHORIZATION \(schema)")
            guard made.ok else { throw BackupError.apiError(made.out) }
            return nil
        }
        let n = psql("SELECT count(*) FROM pg_tables WHERE schemaname = '\(schema)'")
        guard n.ok else { throw BackupError.apiError(n.out) }
        if n.out.isEmpty || n.out == "0" { return nil }
        let df = DateFormatter()
        df.dateFormat = "yyyyMMdd_HHmmss"
        df.timeZone = TimeZone(identifier: "UTC")
        df.locale = Locale(identifier: "en_US_POSIX")
        let base = "\(schema)_pre_restore_\(df.string(from: Date()))"
        var aside = base
        var i = 2
        while true {
            let taken = psql("SELECT 1 FROM pg_namespace WHERE nspname = '\(aside)'")
            guard taken.ok else { throw BackupError.apiError(taken.out) }
            if taken.out != "1" { break }
            if i > 100 { throw BackupError.apiError("no free name to set schema \(schema) aside") }
            aside = "\(base)_\(i)"
            i += 1
        }
        // One statement text, so one transaction: the name is never without a schema.
        let moved = psql("ALTER SCHEMA \(schema) RENAME TO \(aside); CREATE SCHEMA \(schema) AUTHORIZATION \(schema)")
        guard moved.ok else { throw BackupError.apiError("setting schema \(schema) aside: \(moved.out)") }
        return aside
    }

    /// Loads the named schemas from a dump. Each schema in place is set aside
    /// first; only objects inside the named schemas are taken from the dump,
    /// in one transaction. If the load fails the new schemas are dropped and
    /// the ones set aside get their names back. Returns what was set aside.
    static func restoreServiceSchemas(from dumpPath: String, schemas: [String]) throws -> [String] {
        if schemas.isEmpty { return [] }
        for s in schemas where !serviceSchemas.contains(where: { $0.schema == s }) {
            throw BackupError.apiError("the backup names a schema this app does not restore: \"\(s)\"")
        }
        guard containerRunning(postgresContainer) else {
            throw BackupError.apiError("\(postgresContainer) is not running: the records in the backup cannot be restored")
        }
        var asides: [String: String] = [:]
        // Puts every schema back as it was. Returns what went wrong with the
        // first one that could not be put back, nil when all of them were.
        func undo() -> String? {
            var firstError: String?
            for s in schemas {
                var stmt = "DROP SCHEMA IF EXISTS \(s) CASCADE"
                if let a = asides[s] {
                    stmt += "; ALTER SCHEMA \(a) RENAME TO \(s)"
                } else {
                    stmt += "; CREATE SCHEMA \(s) AUTHORIZATION \(s)"
                }
                let back = psql(stmt)
                if !back.ok && firstError == nil {
                    firstError = back.out.isEmpty ? "the database refused" : back.out
                }
            }
            return firstError
        }
        for s in schemas {
            do {
                if let a = try setServiceSchemaAside(s) { asides[s] = a }
            } catch {
                if let undoError = undo() {
                    throw BackupError.apiError("\(plainMessage(error)); and what was set aside could not be put back (\(undoError))")
                }
                throw error
            }
        }
        // --no-privileges: the dump carries the grants of the read-only viewer
        // login, and a database without that login would refuse them and, with
        // --exit-on-error, the whole restore. The database gives the viewer its
        // grants again as each table is created.
        let run = dockerIO(["exec", "-i", postgresContainer, "pg_restore", "--exit-on-error",
                            "--single-transaction", "--no-privileges", "--dbname=\(postgresDB)"]
                           + schemas.map { "--schema=\($0)" }, stdinPath: dumpPath)
        guard run.status == 0 else {
            let loadError = run.output.trimmingCharacters(in: .whitespacesAndNewlines)
            // Only say the previous records are back when they are.
            if let undoError = undo() {
                throw BackupError.apiError("loading the records failed (\(loadError)), and the previous ones could not be put back (\(undoError)): they are still in the database under a _pre_restore_ name")
            }
            throw BackupError.apiError("loading the records failed; the previous ones are back in place: \(loadError)")
        }
        return schemas.compactMap { s in
            asides[s].map { aside in
                "schema \(aside) in database \(postgresDB) (drop it with: docker exec \(postgresContainer) psql -d \(postgresDB) -c 'DROP SCHEMA \(aside) CASCADE')"
            }
        }
    }

    /// Stops the running containers among `containers` and returns the ones
    /// it stopped, for startServices, with what went wrong if one would not
    /// stop. A service that reads its record while the schema under it is
    /// replaced would go on with what it holds in memory, and one that
    /// writes would put rows into the new record before its own start has
    /// looked at it.
    static func stopServices(_ containers: [String]) -> (stopped: [String], error: String?) {
        var stopped: [String] = []
        for c in containers where !stopped.contains(c) && containerRunning(c) {
            let run = docker(["stop", "-t", "30", c])
            guard run.status == 0 else {
                return (stopped, "docker stop \(c): " + run.output.trimmingCharacters(in: .whitespacesAndNewlines))
            }
            stopped.append(c)
        }
        return (stopped, nil)
    }

    /// Starts the containers stopServices stopped. Returns what went wrong
    /// with the first one that would not start, nil when all of them did.
    static func startServices(_ containers: [String]) -> String? {
        var firstError: String?
        for c in containers {
            let run = docker(["start", c])
            if run.status != 0 && firstError == nil {
                firstError = "docker start \(c): " + run.output.trimmingCharacters(in: .whitespacesAndNewlines)
            }
        }
        return firstError
    }

    /// Does what an archive asks of the database (see databaseWork): loads
    /// the schemas its dump holds, and sets aside the schema of each service
    /// whose record it carries as a SQLite file. The services that own them
    /// are stopped for it and started again afterwards, also after a failure
    /// half way. Nothing is loaded under a service that would not stop.
    /// Every failure is kept in lastImportDatabaseProblems and counted.
    static func applyDatabaseWork(restore: [String], legacy: [String], workDir: String) {
        if restore.isEmpty && legacy.isEmpty { return }
        func fail(_ message: String) {
            NSLog("FalconPulsar: the records in the database were not fully restored: \(message)")
            lastImportDatabaseProblems.append(message)
            lastImportErrorCount += 1
        }
        guard containerRunning(postgresContainer) else {
            // Only reachable with legacy stores alone (a dump is refused
            // before anything is changed). A stack with no database reads the
            // SQLite files as it always did; one whose database is merely
            // stopped will not.
            fail("the database is not running, so the records it holds for \(legacy.joined(separator: ", ")) were left in place; if this stack keeps those records in the database, the restored SQLite files will NOT be read")
            return
        }
        let wanted = restore + legacy
        let stop = stopServices(serviceSchemas.filter { wanted.contains($0.schema) }.map { $0.container })
        if let stopError = stop.error {
            fail("stopping the services: \(stopError)")
        } else {
            if !restore.isEmpty {
                do {
                    lastImportSetAside += try restoreServiceSchemas(
                        from: "\(workDir)/\(schemasEntry)", schemas: restore)
                } catch {
                    fail(plainMessage(error))
                }
            }
            for schema in legacy {
                do {
                    if let aside = try setServiceSchemaAside(schema) {
                        lastImportSetAside.append("schema \(aside) in database \(postgresDB)")
                    }
                } catch {
                    fail(plainMessage(error))
                }
            }
        }
        if let startError = startServices(stop.stopped) {
            fail("starting the services again: \(startError)")
        }
    }

    /// Removes the -wal and -shm files beside a store that was just put
    /// back. They belong to the database that was there before: left in
    /// place they are replayed over the restored one, or it is refused as
    /// corrupt. One that cannot be removed is an error, not a detail.
    static func removeStaleSidecars(beside dst: String) throws {
        let fm = FileManager.default
        for sidecar in ["\(dst)-wal", "\(dst)-shm"] where fm.fileExists(atPath: sidecar) {
            do {
                try fm.removeItem(atPath: sidecar)
            } catch {
                throw BackupError.fileError("Could not remove the stale \((sidecar as NSString).lastPathComponent) (\(error.localizedDescription)). The restored \((dst as NSString).lastPathComponent) would be unreadable.")
            }
        }
    }

    /// Reads what an archive asks of the database: the schemas its dump holds
    /// (restore), and the services whose record it carries as a SQLite file
    /// with no dump for them (legacy). Names come from the archive and are
    /// checked against the ones this app knows.
    static func databaseWork(in workDir: String) throws -> (restore: [String], legacy: [String]) {
        let fm = FileManager.default
        var restore: [String] = []
        if fm.fileExists(atPath: "\(workDir)/\(schemasEntry)") {
            var names: [Any] = []
            if let data = try? Data(contentsOf: URL(fileURLWithPath: "\(workDir)/manifest.json")),
               let manifest = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let declared = manifest["database_schemas"] as? [Any] {
                names = declared
            }
            for value in names {
                guard let name = value as? String,
                      serviceSchemas.contains(where: { $0.schema == name }) else {
                    throw BackupError.apiError("the backup names a database schema this app does not restore")
                }
                restore.append(name)
            }
            if restore.isEmpty {
                throw BackupError.apiError("the backup holds a database dump but its manifest does not say which schemas are in it")
            }
        }
        var legacy: [String] = []
        for s in serviceSchemas where !restore.contains(s.schema) {
            if s.legacyStores.contains(where: { fm.fileExists(atPath: "\(workDir)/\($0)") }) {
                legacy.append(s.schema)
            }
        }
        return (restore, legacy)
    }

    // MARK: - Export

    static func export(to outputPath: String, creds: AdminCredentials) throws {
        lastExportProblems = []
        let fm = FileManager.default
        let workDir = NSTemporaryDirectory() + "fpconfig-\(UUID().uuidString)"
        try fm.createDirectory(atPath: workDir, withIntermediateDirectories: true)
        defer { try? fm.removeItem(atPath: workDir) }

        // What went wrong, and what was actually captured. The manifest used to
        // be written from the list of things the export INTENDED to collect,
        // and a section that failed to harvest was replaced by an empty stub —
        // which made a backup silently holding no datasources indistinguishable
        // from one taken on a stack that has none. These accumulate and the
        // manifest is written last.
        var problems: [String] = []
        var capturedSections: [String] = []
        var capturedStores: [String] = []

        // Files
        let filesDir = "\(workDir)/files"
        try fm.createDirectory(atPath: filesDir, withIntermediateDirectories: true)
        for name in ["compose.yml", ".env", "gateway.yaml", "engine-seccomp.json"] {
            let src = "\(homeDir)/\(name)"
            if fm.fileExists(atPath: src) {
                try fm.copyItem(atPath: src, toPath: "\(filesDir)/\(name)")
            }
        }

        // AI configuration lives outside Core entirely — the gateway's
        // providers, models and (Fernet-encrypted) API keys, its semantic
        // registry and knowledge documents, the engine's agents / reports /
        // notification channels, Command Center's own store. None of it is
        // reachable through the Core REST API harvested below. The keys stay
        // Fernet-encrypted with FP_GATEWAY_SECRET (carried in the .env above).
        //
        // Two things this must NOT do, both of which it used to: read a
        // hardcoded ~/falconpulsar/ai-gateway-data/ai_config.db, which captured
        // nothing on a relocated stack and nothing at all of the other four
        // stores; and copy the files host-side, which misses every commit still
        // sitting in a -wal sidecar.
        let dirs = Self.stackDirs()
        for store in Self.configStores(dirs) {
            switch Self.snapshotConfigStore(store) {
            case .captured(let data):
                fm.createFile(atPath: "\(workDir)/\(Self.storeEntryName(store.rel))", contents: data)
                capturedStores.append(store.rel)
            case .absent:
                continue  // not installed on this stack
            case .failed(let why):
                // A store that exists but could not be snapshotted is a hole in
                // the backup. Record it so the archive cannot pass for complete.
                problems.append("\(store.rel): \(why)")
            }
        }

        // The records the AI Engine and Command Center keep in the stack's
        // database: one dump of their schemas, taken by the database itself
        // as one snapshot. A database that is not running is a hole in the
        // backup, said like any other.
        var capturedSchemas: [String] = []
        do {
            capturedSchemas = try Self.dumpServiceSchemas(to: "\(workDir)/\(Self.schemasEntry)")
        } catch {
            problems.append("database: \(error.localizedDescription)")
        }

        // API harvest. The list mirrors backup.go in console/. Each section
        // is fetched via harvestPaginated() which walks has_more / next_offset
        // until exhaustion — this is required for /api/v1/series, which the
        // Core server hard-caps at output_max_rows (default 1000) per page
        // regardless of any ?limit= the client asks for. Without pagination
        // large installations were silently truncated at 1000 series.
        let apiDir = "\(workDir)/api"
        try fm.createDirectory(atPath: apiDir, withIntermediateDirectories: true)
        let sections: [(file: String, path: String, key: String)] = [
            ("roles.json",         "/api/v1/roles",                                "roles"),
            ("users.json",         "/api/v1/users",                                "users"),
            ("asset-types.json",   "/api/v1/asset-types",                          "asset_types"),
            ("assets.json",        "/api/v1/assets?include_system=1",              "assets"),
            ("datasources.json",   "/api/v1/datasources",                          "datasources"),
            ("series.json",        "/api/v1/series?include_engineering=true",      "series"),
            ("mappings.json",      "/api/v1/mappings",                             "mappings"),
            ("relationships.json", "/api/v1/relationships",                        "relationships"),
            ("annotations.json",   "/api/v1/annotations",                          "annotations"),
        ]
        for sec in sections {
            do {
                let data = try Self.harvestPaginated(path: sec.path, sectionKey: sec.key,
                                                     token: creds.token)
                fm.createFile(atPath: "\(apiDir)/\(sec.file)", contents: data)
                capturedSections.append(sec.key)
            } catch {
                // A section that failed to harvest is NOT written at all. An
                // empty stub made "the server refused this endpoint" look
                // exactly like "this stack has none of these", so a backup
                // missing every datasource imported cleanly and produced an
                // empty plant. Import treats an absent section as "not in this
                // archive" and leaves the target's own data alone.
                problems.append("\(sec.key): \(error.localizedDescription)")
            }
        }

        // v3: the complete server bundle — password hashes, MFA secrets, API
        // tokens, roles, layouts, favorites, labels, preferences, and the
        // datasource credentials the public endpoints mask. This is the ONLY
        // source of the secrets a real "restore a server" needs; the whole
        // backup is AES-encrypted so these never touch disk in the clear. Fetch
        // it last, after the plain REST sections. The client treats the
        // response as an opaque blob; it moves the bytes verbatim (GET body →
        // zip → POST body) without parsing.
        var bundleCaptured = false
        let bundleURL = URL(string: "\(coreBaseURL)/api/v1/admin/config-bundle")!
        var bundleReq = URLRequest(url: bundleURL)
        bundleReq.addValue("Bearer \(creds.token)", forHTTPHeaderField: "Authorization")
        do {
            let (bundle, _) = try syncRequest(bundleReq)
            if !bundle.isEmpty {
                fm.createFile(atPath: "\(apiDir)/config-bundle.json", contents: bundle)
                bundleCaptured = true
            }
        } catch {
            // Without the bundle there are no password hashes and no datasource
            // credentials. That is a materially incomplete backup, not a detail
            // — a server too old to expose the endpoint still restores, but the
            // user has to be told what they are not getting.
            problems.append("config-bundle: \(error.localizedDescription)")
        }

        // manifest.json, written LAST so it can state what this archive
        // actually contains rather than what the export set out to collect.
        let hostName = Host.current().localizedName ?? "unknown"
        let df = ISO8601DateFormatter()
        let manifest: [String: Any] = [
            "format_version": Int(formatVersion),
            "falconpulsar_version": (Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String) ?? "dev",
            "exported_at": df.string(from: Date()),
            "source_host": hostName,
            "source_platform": "macOS",
            "sections": capturedSections,
            "config_stores": capturedStores,
            "database_schemas": capturedSchemas,
            "bundle": bundleCaptured,
            "incomplete": !problems.isEmpty,
            "errors": problems
        ]
        let manifestData = try JSONSerialization.data(withJSONObject: manifest, options: [.prettyPrinted])
        fm.createFile(atPath: "\(workDir)/manifest.json", contents: manifestData)

        // Zip
        let zipPath = NSTemporaryDirectory() + "fpconfig-\(UUID().uuidString).zip"
        defer { try? fm.removeItem(atPath: zipPath) }
        try zipDirectory(at: workDir, to: zipPath)

        let plain = try Data(contentsOf: URL(fileURLWithPath: zipPath))
        let encrypted = try encrypt(plain, username: creds.username, password: creds.password)
        try encrypted.write(to: URL(fileURLWithPath: outputPath))

        // The file is written either way — a partial backup beats none — but
        // the caller must not report this as a success.
        lastExportProblems = problems
    }

    // MARK: - Import

    static func importBackup(from inputPath: String, creds: AdminCredentials) throws {
        lastImportErrorCount = 0
        var activeCreds = creds
        // Core's address, captured ONCE. coreBaseURL re-reads FP_REST_PORT from
        // .env, and the restore below overwrites that .env part-way through —
        // every call made after that point would otherwise be aimed at whatever
        // port the backup carried, which on this host is very likely dead.
        let baseURL = coreBaseURL
        let fm = FileManager.default
        let encrypted = try Data(contentsOf: URL(fileURLWithPath: inputPath))
        let plain = try decrypt(encrypted, username: creds.username, password: creds.password)

        let tmpZip = NSTemporaryDirectory() + "fpconfig-in-\(UUID().uuidString).zip"
        try plain.write(to: URL(fileURLWithPath: tmpZip))
        defer { try? fm.removeItem(atPath: tmpZip) }

        let workDir = NSTemporaryDirectory() + "fpconfig-in-\(UUID().uuidString)"
        try unzipArchive(at: tmpZip, to: workDir)
        defer { try? fm.removeItem(atPath: workDir) }

        // What this archive asks of the database, decided before anything is
        // changed: a dump to load must have a database to load it into.
        lastImportSetAside = []
        lastImportDatabaseProblems = []
        lastImportUsersNeedingPassword = []
        let dbWork = try Self.databaseWork(in: workDir)
        if !dbWork.restore.isEmpty && !Self.containerRunning(Self.postgresContainer) {
            throw BackupError.apiError("This backup holds records the AI Engine or Command Center keep in the database, but the database is not running. Start the stack and import again. Nothing was changed.")
        }

        // Restore config files
        let filesDir = "\(workDir)/files"
        if fm.fileExists(atPath: filesDir) {
            // Preserve the target host's machine-specific .env values (absolute
            // paths + uid/gid) — never transplant the backup's. A backup taken
            // on another host carries ITS FP_DATA_DIR etc.; restoring those
            // verbatim repoints core's bind mount at a path that doesn't exist
            // here -> Docker mounts an empty dir -> core crash-loops on first
            // run. Capture BEFORE the backup's .env overwrites the current one.
            var preservedEnv = Self.readEnvValues(keys: Self.machineSpecificEnvKeys + Self.keepIfMissingEnvKeys)
            // Capture target destinations before the source .env is extracted,
            // including defaults that the target has not written explicitly.
            let dirs = Self.stackDirs()
            let targetDefaults = [
                "FP_HOME": homeDir,
                "FP_DATA_DIR": envValue("FP_DATA_DIR") ?? "\(homeDir)/data",
                "FP_GATEWAY_DATA_DIR": dirs.gateway,
                "FP_ENGINE_DATA_DIR": dirs.engine,
                "FP_COPILOT_DATA_DIR": dirs.copilot,
                "FP_GATEWAY_CONFIG": "\(homeDir)/gateway.yaml"
            ]
            for (key, value) in targetDefaults where preservedEnv[key, default: ""].isEmpty {
                preservedEnv[key] = value
            }
            for name in ["compose.yml", ".env", "gateway.yaml", "engine-seccomp.json"] {
                let src = "\(filesDir)/\(name)"
                let dst = "\(homeDir)/\(name)"
                if fm.fileExists(atPath: src) {
                    try? fm.removeItem(atPath: dst)
                    try fm.copyItem(atPath: src, toPath: dst)
                }
            }
            // AI configuration stores → back into their real volumes, so
            // providers, models, encrypted keys, the semantic registry, the
            // knowledge documents and the engine's agents / reports /
            // notification channels all come back. The services read them at
            // startup, so they apply on the next stack restart (prompted below).
            //
            // Two things this has to get right: the destination comes from the
            // resolved data dirs, not a hardcoded ai-gateway-data, or a
            // relocated stack restores into a directory nothing reads; and the
            // -wal / -shm sidecars beside the destination MUST go. The file is
            // replaced underneath a running container, and a stale WAL
            // belonging to the OLD database would either be replayed over the
            // restored one (silently reverting it) or rejected as corrupt.
            for store in Self.configStores(dirs) {
                let src = "\(workDir)/\(Self.storeEntryName(store.rel))"
                guard fm.fileExists(atPath: src), !store.hostDir.isEmpty else { continue }
                let dst = "\(store.hostDir)/\(store.rel)"
                try? fm.createDirectory(atPath: (dst as NSString).deletingLastPathComponent,
                                        withIntermediateDirectories: true)
                try? fm.removeItem(atPath: dst)
                try fm.copyItem(atPath: src, toPath: dst)
                try Self.removeStaleSidecars(beside: dst)
            }
            // The records in the database. The services that own them are
            // stopped for it (one that kept running would go on with what it
            // holds in memory and write into the new record) and started
            // again afterwards. An archive from before the move carries a
            // SQLite file and no dump: the schema is then set aside, empty,
            // so the service copies the restored file in on its next start.
            Self.applyDatabaseWork(restore: dbWork.restore, legacy: dbWork.legacy, workDir: workDir)
            sanitizeRestoredEnv(preserved: preservedEnv)
        }

        // Push API data back in dependency order. v2-aware: handles the new
        // sections (asset-types, series, relationships, annotations) if
        // present in the zip. Strips server-assigned fields before POSTing
        // so the target server mints fresh IDs by natural key.
        //
        // For each section we try the keyed-by-entity convention first
        // ({"users":[...]}, {"series":[...]}), fall back to bare-array,
        // then a generic {"items":[...]} wrapper.
        let apiDir = "\(workDir)/api"

        // v3: apply the complete server bundle FIRST — it restores users (with
        // their password hashes + MFA), roles, API tokens, and the canvas
        // layout/favorite/label/preference KV verbatim via the admin endpoint.
        // The bytes are POSTed opaquely (no parsing/transform). When it applies,
        // the users+roles REST sections below are skipped so a verbatim,
        // password-preserving restore isn't overwritten by the password-less
        // REST create path (which would only add duplicates / 409s).
        var bundleApplied = false
        var bundleRaw: Data?   // kept: the datasource secrets are applied after the create pass
        let bundleFilePath = "\(apiDir)/config-bundle.json"
        if fm.fileExists(atPath: bundleFilePath),
           let bundleData = try? Data(contentsOf: URL(fileURLWithPath: bundleFilePath)) {
            bundleRaw = bundleData
            let bundleURL = URL(string: "\(baseURL)/api/v1/admin/config-bundle")!
            var req = URLRequest(url: bundleURL)
            req.httpMethod = "POST"
            req.addValue("Bearer \(activeCreds.token)", forHTTPHeaderField: "Authorization")
            req.addValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = bundleData
            if (try? syncRequest(req)) != nil {
                bundleApplied = true
                activeCreds = try authenticateAsAdmin(username: creds.username, password: creds.password, baseURL: baseURL)
                NSLog("FalconPulsar: config-bundle restored (users w/ passwords, MFA, API tokens, roles, layouts) — skipping REST users+roles sections")
            } else {
                NSLog("FalconPulsar: config-bundle POST FAILED — users/passwords/tokens/layouts NOT restored; falling back to REST users+roles")
            }
        }

        let sections: [(file: String, path: String, key: String)] = [
            ("roles.json",         "/api/v1/roles",         "roles"),
            ("asset-types.json",   "/api/v1/asset-types",   "asset_types"),
            ("users.json",         "/api/v1/users",         "users"),
            ("datasources.json",   "/api/v1/datasources",   "datasources"),
            ("assets.json",        "/api/v1/assets",        "assets"),
            ("series.json",        "/api/v1/series",        "series"),
            ("mappings.json",      "/api/v1/mappings",      "mappings"),
            ("relationships.json", "/api/v1/relationships", "relationships"),
            ("annotations.json",   "/api/v1/annotations",   "annotations"),
        ]
        for sec in sections {
            // When the v3 bundle applied, users + roles were restored verbatim
            // (with password hashes + secrets). Re-running the REST create path
            // for them would only add password-less duplicates / 409s.
            if bundleApplied && (sec.key == "users" || sec.key == "roles") {
                continue
            }
            let filePath = "\(apiDir)/\(sec.file)"
            guard fm.fileExists(atPath: filePath),
                  let json = try? Data(contentsOf: URL(fileURLWithPath: filePath)) else {
                continue
            }
            var items = Self.extractItems(from: json, sectionKey: sec.key)
            if sec.key == "assets" {
                // GET /api/v1/assets walks the metadata B-tree in sorted BYTE
                // order over "_asset/id/<decimal>", so id 100 comes back before
                // id 95. Restored in that order a child can be POSTed before its
                // parent; Core then auto-creates the parent as a bare
                // placeholder, and the real parent's own POST comes back 409 —
                // counted as a benign skip, losing its asset type, properties
                // and status with nothing reported.
                items = Self.orderAssetsParentsFirst(items)
            }
            // Series restore their FULL config in one bulk call: POST
            // /api/v1/series/bulk resolves the asset by path AND applies the
            // engineering limits + alarm thresholds, unlike the per-item POST
            // /api/v1/series (which requires an "asset" field the export never
            // emits and drops the limits/thresholds entirely).
            if sec.key == "series" {
                Self.importSeriesBulk(items: items, creds: activeCreds, coreBaseURL: baseURL)
                continue
            }
            for raw in items {
                var item = Self.stripServerIDs(raw)
                if sec.key == "datasources" {
                    // GET /api/v1/datasources masks password/token/client_key/
                    // private_key, and the create handler has no unmask step —
                    // so POSTing this straight through stores the mask AS the
                    // credential, leaving a datasource that looks configured and
                    // cannot authenticate. Drop those keys here and let
                    // restoreDatasourceSecrets put the real values back.
                    item = Self.stripMaskedSecrets(item)
                }
                if sec.key == "users" {
                    item = Self.userForCreate(item)
                }
                let url = URL(string: "\(baseURL)\(sec.path)")!
                var req = URLRequest(url: url)
                req.httpMethod = "POST"
                req.addValue("Bearer \(activeCreds.token)", forHTTPHeaderField: "Authorization")
                req.addValue("application/json", forHTTPHeaderField: "Content-Type")
                req.httpBody = try? JSONSerialization.data(withJSONObject: item)
                if sec.key == "users" {
                    let answer = Self.requestResult(req)
                    switch Self.userCreateOutcome(status: answer.status, body: answer.body) {
                    case .created:
                        if let name = item["username"] as? String, !name.isEmpty {
                            Self.lastImportUsersNeedingPassword.append(name)
                        }
                    case .alreadyThere:
                        break
                    case .refused:
                        Self.lastImportErrorCount += 1
                    }
                    continue
                }
                // Count (don't swallow) a server rejection so the caller can warn
                // — a rejected datasource/mapping means dead series after restore.
                if Self.isImportFailure(Self.requestStatus(req)) { Self.lastImportErrorCount += 1 }
            }
        }

        // The datasources were created without their secrets (the public export
        // masks them). Put the real credentials back now that the rows exist.
        Self.restoreDatasourceSecrets(bundle: bundleRaw, creds: activeCreds, coreBaseURL: baseURL)
    }

    /// .env keys tied to the HOST the stack runs on — absolute host paths and
    /// the host uid/gid — rather than the logical configuration. On restore
    /// they must keep the TARGET host's values, never the backup's, or a
    /// cross-host restore repoints core's bind mount at a non-existent path
    /// and the container crash-loops. Everything else in .env (secrets, ports,
    /// flags, admin user) is portable and carried from the backup.
    ///
    /// FP_HOME is the install directory itself, written as an absolute host
    /// path by every installer. compose.yml mounts ${FP_HOME}/nginx.conf into
    /// the ui and ${FP_HOME}/auth-policy.json into copilot, so carrying the
    /// backup's value onto a host that installed elsewhere points both bind
    /// mounts at a path that does not exist — and Docker answers a missing bind
    /// source by CREATING a root-owned directory where a file belongs.
    static let machineSpecificEnvKeys = [
        "FP_HOME",
        "FP_DATA_DIR", "FP_GATEWAY_DATA_DIR", "FP_ENGINE_DATA_DIR", "FP_COPILOT_DATA_DIR",
        "FP_GATEWAY_CONFIG", "FP_UID", "FP_GID",
        // The database's passwords: the running database still expects the
        // target's (it takes new ones only on its next start), so they are kept.
        "FP_PG_ADMIN_PASSWORD", "FP_PG_GATEWAY_PASSWORD",
        "FP_PG_ENGINE_PASSWORD", "FP_PG_COPILOT_PASSWORD",
        "FP_PG_VIEWER_PASSWORD",
    ]

    /// Portable secrets the backup's .env normally carries (its value wins),
    /// but that an older backup may predate. When the restored .env has no
    /// non-empty line for one, the target's value is kept instead of leaving
    /// it unset. FP_MCP_TOKEN pairs the outside assistant service with
    /// ai-gateway; both read it from this one .env. Same rule as the console's
    /// keepIfMissingEnvKeys.
    static let keepIfMissingEnvKeys = [
        "FP_MCP_TOKEN",
    ]

    /// Reads the given keys out of the stack's current .env (KEY=VALUE lines).
    /// Comment/blank lines are skipped; keys absent from the file are omitted.
    static func readEnvValues(keys: [String]) -> [String: String] {
        let envPath = "\(homeDir)/.env"
        guard let content = try? String(contentsOfFile: envPath, encoding: .utf8) else { return [:] }
        let want = Set(keys)
        var out: [String: String] = [:]
        for line in content.components(separatedBy: "\n") {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.isEmpty || trimmed.hasPrefix("#") { continue }
            guard let eq = trimmed.firstIndex(of: "=") else { continue }
            let key = String(trimmed[..<eq])
            if want.contains(key) {
                out[key] = String(trimmed[trimmed.index(after: eq)...])
            }
        }
        return out
    }

    /// Fixes up a restored .env in place:
    ///  1. rewrites any FP_AI_GATEWAY_ENABLED line to "true" (a legacy-only
    ///     key kept for older fp/tray binaries; nothing may re-persist a
    ///     disabled state);
    ///  2. re-applies the target host's machine-specific keys (`preserved`,
    ///     captured before the backup overwrote .env) over whatever the backup
    ///     carried, so a backup from another host cannot repoint this host's
    ///     data dirs / uid-gid.
    static func sanitizeRestoredEnv(preserved: [String: String] = [:]) {
        let envPath = "\(homeDir)/.env"
        guard let content = try? String(contentsOfFile: envPath, encoding: .utf8) else { return }
        var mutated = false
        var lines = content.components(separatedBy: "\n")

        for i in lines.indices {
            let trimmed = lines[i].trimmingCharacters(in: .whitespaces)
            if trimmed.hasPrefix("FP_AI_GATEWAY_ENABLED="), trimmed != "FP_AI_GATEWAY_ENABLED=true" {
                lines[i] = "FP_AI_GATEWAY_ENABLED=true"
                mutated = true
            }
        }

        // Re-apply preserved host-specific values: overwrite in place where
        // present, append when the backup's .env lacked the key entirely.
        for key in machineSpecificEnvKeys {
            guard let val = preserved[key] else { continue }
            let newLine = "\(key)=\(val)"
            var found = false
            for i in lines.indices {
                if lines[i].trimmingCharacters(in: .whitespaces).hasPrefix("\(key)=") {
                    if lines[i] != newLine { lines[i] = newLine; mutated = true }
                    found = true
                    break
                }
            }
            if !found { lines.append(newLine); mutated = true }
        }

        // Portable secrets the backup predates: the target's value only when
        // the restored .env has no non-empty line for the key; an empty line
        // is filled in place.
        for key in keepIfMissingEnvKeys {
            guard let val = preserved[key], !val.isEmpty else { continue }
            var present = false
            var emptyAt: Int? = nil
            for i in lines.indices {
                let t = lines[i].trimmingCharacters(in: .whitespaces)
                guard t.hasPrefix("\(key)=") else { continue }
                if t == "\(key)=" { emptyAt = i; continue }
                present = true
                break
            }
            if present { continue }
            if let at = emptyAt {
                lines[at] = "\(key)=\(val)"
            } else {
                lines.append("\(key)=\(val)")
            }
            mutated = true
        }

        if mutated {
            try? lines.joined(separator: "\n").write(toFile: envPath, atomically: true, encoding: .utf8)
        }
    }

    /// Walks the has_more / next_offset pagination envelope on a list
    /// endpoint until exhaustion and returns a single JSON document of the
    /// form `{"<sectionKey>": [...]}`. Required for /api/v1/series, which
    /// Core caps at output_max_rows (default 1000) per page regardless of
    /// the client-supplied limit.
    ///
    /// Any failed or malformed page fails the whole section so the caller
    /// records an incomplete export instead of publishing truncated data.
    static func harvestPaginated(path: String, sectionKey: String, token: String) throws -> Data {
        try harvestPaginated(path: path, sectionKey: sectionKey) { paged in
            guard let url = URL(string: "\(coreBaseURL)\(paged)") else {
                throw BackupError.apiError("could not build a URL for \(paged)")
            }
            var req = URLRequest(url: url)
            req.addValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            return try syncRequest(req).0
        }
    }

    static func harvestPaginated(path: String, sectionKey: String, maxIterations: Int = 10_000,
                                 fetch: (String) throws -> Data) throws -> Data {
        let pageLimit = 1000
        var all: [Any] = []
        var offset = 0
        let separator = path.contains("?") ? "&" : "?"

        for _ in 0..<max(0, maxIterations) {
            let paged = "\(path)\(separator)limit=\(pageLimit)&offset=\(offset)"
            let data = try fetch(paged)
            let parsed = try JSONSerialization.jsonObject(with: data)
            var pageItems: [Any]?
            var hasMore = false
            var explicitOffset: Int?
            if let obj = parsed as? [String: Any] {
                for key in [sectionKey, sectionKey.replacingOccurrences(of: "_", with: "-"), "items"] {
                    guard let value = obj[key] else { continue }
                    guard let items = value as? [Any] else {
                        throw BackupError.apiError("GET \(paged): invalid \(key) array")
                    }
                    pageItems = items
                    break
                }
                if let more = obj["has_more"] {
                    // NSNumber bridges numeric 0/1 to Bool too; require a JSON boolean.
                    guard let flag = more as? NSNumber, CFGetTypeID(flag) == CFBooleanGetTypeID() else {
                        throw BackupError.apiError("GET \(paged): invalid has_more")
                    }
                    hasMore = flag.boolValue
                }
                if let next = obj["next_offset"] {
                    guard let number = next as? NSNumber,
                          CFGetTypeID(number) != CFBooleanGetTypeID(),
                          !["f", "d"].contains(String(cString: number.objCType)),
                          let value = Int(number.stringValue), value >= 0 else {
                        throw BackupError.apiError("GET \(paged): invalid next_offset")
                    }
                    explicitOffset = value
                }
            } else if let bare = parsed as? [Any] {
                pageItems = bare
            }
            guard let items = pageItems else {
                throw BackupError.apiError("GET \(paged): missing item array")
            }
            let (defaultOffset, overflow) = offset.addingReportingOverflow(items.count)
            guard !overflow else {
                throw BackupError.apiError("GET \(paged): pagination offset overflow")
            }
            let nextOffset = explicitOffset ?? defaultOffset
            all.append(contentsOf: items)
            if !hasMore {
                return try JSONSerialization.data(withJSONObject: [sectionKey: all, "count": all.count])
            }
            guard nextOffset > offset, !items.isEmpty else {
                throw BackupError.apiError("GET \(paged): pagination did not advance")
            }
            offset = nextOffset
        }
        throw BackupError.apiError("Harvest \(sectionKey): exceeded \(maxIterations) pages before completion")
    }

    /// Normalise a list-endpoint JSON response into a flat array of objects.
    /// The Core API has three possible shapes:
    ///   - `[{...}, {...}]`                  ← bare array
    ///   - `{"items": [...]}`                ← generic wrapper
    ///   - `{"users": [...]}`                ← keyed by entity name
    static func extractItems(from data: Data, sectionKey: String) -> [[String: Any]] {
        // Bare array first
        if let arr = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]] {
            return arr
        }
        // Object wrapper
        guard let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return []
        }
        if let arr = obj[sectionKey] as? [[String: Any]] { return arr }
        if let arr = obj["items"] as? [[String: Any]] { return arr }
        // Aliases: hyphen↔underscore, singular form
        let dashed = sectionKey.replacingOccurrences(of: "_", with: "-")
        if let arr = obj[dashed] as? [[String: Any]] { return arr }
        if sectionKey.hasSuffix("s") {
            let singular = String(sectionKey.dropLast())
            if let arr = obj[singular] as? [[String: Any]] { return arr }
        }
        return []
    }

    /// Strip server-assigned fields so POST creates a fresh record with
    /// natural-key matching instead of cloning source-instance IDs.
    static func stripServerIDs(_ item: [String: Any]) -> [String: Any] {
        let stripKeys: Set<String> = [
            "id", "created_at", "updated_at", "disk_bytes",
            "point_count", "first_timestamp", "last_timestamp",
            "last_value_ts", "last_value",
        ]
        var out: [String: Any] = [:]
        out.reserveCapacity(item.count)
        for (k, v) in item where !stripKeys.contains(k) {
            out[k] = v
        }
        return out
    }

    /// Sorts assets so every one is preceded by its ancestors, using the
    /// hierarchy path rather than the id.
    ///
    /// Ordering by id does not work: Core returns assets in sorted BYTE order
    /// over "_asset/id/<decimal>", so "100" sorts before "95". Ordering by path
    /// DEPTH does, because a parent's path is always a proper prefix of its
    /// children's and therefore strictly shallower. Ties keep their original
    /// relative order, so a restore is reproducible.
    ///
    /// Entries with no usable path keep their order and go last — nothing can
    /// be known about their placement.
    static func orderAssetsParentsFirst(_ items: [[String: Any]]) -> [[String: Any]] {
        func depth(_ item: [String: Any]) -> Int? {
            guard let path = item["path"] as? String, !path.isEmpty else { return nil }
            return path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
                       .filter { $0 == "/" }.count
        }
        var withPath: [(depth: Int, order: Int, item: [String: Any])] = []
        var withoutPath: [[String: Any]] = []
        for (i, item) in items.enumerated() {
            if let d = depth(item) {
                withPath.append((d, i, item))
            } else {
                withoutPath.append(item)
            }
        }
        // Swift's sort is not stable, so the original position breaks ties.
        withPath.sort { $0.depth == $1.depth ? $0.order < $1.order : $0.depth < $1.depth }
        return withPath.map { $0.item } + withoutPath
    }

    /// What Core substitutes for password / token / client_key / private_key on
    /// the public datasource endpoints (FP_SECRET_MASK in rest_common.h). It
    /// must never be written back as if it were a credential.
    static let secretMask = "********"

    /// Mirrors SECRET_CONFIG_KEYS in falconpulsar-core's rest_common.c. Keep
    /// the two in step.
    static let secretConfigKeys = ["password", "token", "client_key", "private_key"]

    /// Removes config keys whose value is the mask, so a create never persists
    /// "********" as a real credential. Keys holding a genuine value are left
    /// alone — a backup taken from a Core old enough to return unmasked configs
    /// still restores directly.
    static func stripMaskedSecrets(_ item: [String: Any]) -> [String: Any] {
        guard var config = item["config"] as? [String: Any] else { return item }
        for key in secretConfigKeys where config[key] as? String == secretMask {
            config.removeValue(forKey: key)
        }
        var out = item
        out["config"] = config
        return out
    }

    /// Writes the real credentials over the datasources the create pass just
    /// made from the masked public export. The values come from
    /// GET /api/v1/admin/config-bundle — the admin-only channel that already
    /// carries password hashes and MFA secrets, and the archive as a whole is
    /// encrypted.
    ///
    /// Matched by NAME, not id: the target mints its own ids. A datasource the
    /// bundle has a secret for but the target does not hold is skipped — its
    /// own create already counted as a failure.
    static func restoreDatasourceSecrets(bundle: Data?, creds: AdminCredentials,
                                         coreBaseURL: String) {
        guard let bundle = bundle,
              let obj = try? JSONSerialization.jsonObject(with: bundle) as? [String: Any],
              let secrets = obj["datasource_secrets"] as? [[String: Any]],
              !secrets.isEmpty else {
            // A v1/v2 archive, or one taken from a Core that predates the
            // section. Nothing to apply; the datasources keep whatever the
            // create stored.
            return
        }

        // Resolve name -> id on the target.
        var idByName: [String: String] = [:]
        let listURL = URL(string: "\(coreBaseURL)/api/v1/datasources")!
        var listReq = URLRequest(url: listURL)
        listReq.addValue("Bearer \(creds.token)", forHTTPHeaderField: "Authorization")
        if let (data, _) = try? syncRequest(listReq) {
            for ds in extractItems(from: data, sectionKey: "datasources") {
                if let name = ds["name"] as? String, let id = ds["id"] as? NSNumber {
                    idByName[name] = id.stringValue
                }
            }
        }

        for secret in secrets {
            guard let name = secret["name"] as? String,
                  let id = idByName[name],
                  var config = secret["config"] as? [String: Any] else { continue }
            // Never write the mask, even from the bundle.
            for key in secretConfigKeys where config[key] as? String == secretMask {
                config.removeValue(forKey: key)
            }
            let url = URL(string: "\(coreBaseURL)/api/v1/datasources/\(id)")!
            var req = URLRequest(url: url)
            // PATCH, not PUT: Core routes PUT /api/v1/datasources/<id> only to the
            // mqtt/subscriptions subpath and answers anything else with
            // "Unknown datasource PUT action". The config update is the PATCH handler.
            req.httpMethod = "PATCH"
            req.addValue("Bearer \(creds.token)", forHTTPHeaderField: "Authorization")
            req.addValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try? JSONSerialization.data(withJSONObject: ["config": config])
            if isImportFailure(requestStatus(req)) { lastImportErrorCount += 1 }
        }
    }

    /// POST /api/v1/series requires an "asset" field (the asset PATH) to place
    /// the series under. GET /api/v1/series emits the full series "path"
    /// ("name@asset.path") and a numeric "asset_id", but never a bare "asset" —
    /// so derive it from the path on import. No-op when "asset" is already
    /// present or the path has no "@".
    static func ensureSeriesAsset(_ item: [String: Any]) -> [String: Any] {
        if let a = item["asset"] as? String, !a.isEmpty { return item }
        guard let path = item["path"] as? String,
              let at = path.firstIndex(of: "@") else {
            return item
        }
        var out = item
        out["asset"] = String(path[path.index(after: at)...])
        return out
    }

    /// Restores series via POST /api/v1/series/bulk — which resolves the asset
    /// by path AND applies the engineering limits + alarm thresholds carried in
    /// the export, so series arrive ready to use (definition + limits + alarm
    /// setpoints). Batched under the server's 5000-item bulk cap.
    static func importSeriesBulk(items: [[String: Any]], creds: AdminCredentials, coreBaseURL: String) {
        let batchSize = 1000
        var start = 0
        while start < items.count {
            let end = min(start + batchSize, items.count)
            let batch = items[start..<end].map { ensureSeriesAsset(stripServerIDs($0)) }
            start = end
            let payload: [String: Any] = ["series": batch]
            guard let body = try? JSONSerialization.data(withJSONObject: payload) else {
                Self.lastImportErrorCount += batch.count
                continue
            }
            let url = URL(string: "\(coreBaseURL)/api/v1/series/bulk")!
            var req = URLRequest(url: url)
            req.httpMethod = "POST"
            req.addValue("Bearer \(creds.token)", forHTTPHeaderField: "Authorization")
            req.addValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = body
            do {
                let (data, _) = try Self.syncRequest(req)
                Self.lastImportErrorCount += Self.countSeriesImportErrors(data, expectedCount: batch.count)
            } catch {
                Self.lastImportErrorCount += batch.count
            }
        }
    }

    /// HTTP 200 does not mean every series was restored. Validate every result.
    static func countSeriesImportErrors(_ data: Data, expectedCount: Int) -> Int {
        guard let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let results = json["results"] as? [[String: Any]], results.count == expectedCount,
              results.allSatisfy({ $0["status"] is String }) else {
            return expectedCount
        }
        return results.filter { row in
            guard let status = row["status"] as? String else { return true }
            return status != "created" && status != "exists"
        }.count
    }
}

// Import CommonCrypto for PBKDF2 (bridging)
import CommonCrypto
