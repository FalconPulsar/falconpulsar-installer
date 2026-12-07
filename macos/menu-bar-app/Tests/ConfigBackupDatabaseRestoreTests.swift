// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

import Foundation
import XCTest
@testable import FalconPulsarMenuBar

/// The records the services keep in the database, on import. No Docker: the
/// app's one way of running `docker` is replaced by a script of answers.
final class ConfigBackupDatabaseRestoreTests: XCTestCase {
    private typealias Runner = ([String], String?, String?) -> (status: Int32, output: String)

    private var savedRunner: Runner!
    private var calls: [[String]] = []
    /// Containers `docker inspect` reports as running.
    private var running: Set<String> = []
    /// Containers `docker stop` / `docker start` refuse.
    private var refuseStop: Set<String> = []
    private var refuseStart: Set<String> = []
    private var loadFails = false
    private var undoFails = false

    override func setUp() {
        super.setUp()
        savedRunner = ConfigBackup.dockerRunner
        calls = []
        running = ["falconpulsar-postgres", "falconpulsar-ai-gateway",
                   "falconpulsar-ai-engine", "falconpulsar-copilot"]
        refuseStop = []
        refuseStart = []
        loadFails = false
        undoFails = false
        ConfigBackup.lastImportErrorCount = 0
        ConfigBackup.lastImportSetAside = []
        ConfigBackup.lastImportDatabaseProblems = []
        ConfigBackup.dockerRunner = { [unowned self] args, _, _ in self.answer(args) }
    }

    override func tearDown() {
        ConfigBackup.dockerRunner = savedRunner
        super.tearDown()
    }

    /// A database where every service schema exists and holds tables.
    private func answer(_ args: [String]) -> (status: Int32, output: String) {
        calls.append(args)
        switch args.first {
        case "inspect":
            return (0, running.contains(args.last ?? "") ? "true\n" : "false\n")
        case "stop":
            let name = args.last ?? ""
            if refuseStop.contains(name) { return (1, "cannot stop container") }
            running.remove(name)
            return (0, name)
        case "start":
            let name = args.last ?? ""
            if refuseStart.contains(name) { return (1, "cannot start container") }
            running.insert(name)
            return (0, name)
        case "exec":
            if args.contains("pg_restore") {
                return loadFails ? (1, "pg_restore: error: could not execute query") : (0, "")
            }
            let statement = args.last ?? ""
            if statement.hasPrefix("DROP SCHEMA IF EXISTS") {
                return undoFails ? (1, "ERROR: cannot drop schema") : (0, "")
            }
            if statement.contains("_pre_restore_") && statement.hasPrefix("SELECT 1") { return (0, "") }
            if statement.hasPrefix("SELECT 1 FROM pg_namespace") { return (0, "1") }
            if statement.hasPrefix("SELECT count(*) FROM pg_tables") { return (0, "3") }
            return (0, "")
        default:
            return (1, "unexpected docker \(args.joined(separator: " "))")
        }
    }

    private var loads: [[String]] { calls.filter { $0.contains("pg_restore") } }

    private func message(_ body: () throws -> Void) -> String {
        do {
            try body()
        } catch {
            return error.localizedDescription
        }
        XCTFail("expected an error")
        return ""
    }

    func testTheLoadLeavesTheDumpsGrantsOutAndSaysHowToDropWhatWasSetAside() throws {
        let aside = try ConfigBackup.restoreServiceSchemas(from: "/nonexistent.dump", schemas: ["engine"])

        XCTAssertEqual(loads.count, 1)
        let argv = try XCTUnwrap(loads.first)
        for flag in ["--exit-on-error", "--single-transaction", "--no-privileges", "--schema=engine"] {
            XCTAssertTrue(argv.contains(flag), "pg_restore ran without \(flag): \(argv)")
        }
        XCTAssertEqual(aside.count, 1)
        XCTAssertTrue(aside[0].hasPrefix("schema engine_pre_restore_"), aside[0])
        XCTAssertTrue(aside[0].contains("docker exec falconpulsar-postgres psql -d falconpulsar -c 'DROP SCHEMA engine_pre_restore_"), aside[0])
    }

    func testNothingIsSetAsideWhenTheDatabaseIsNotRunning() {
        running.remove("falconpulsar-postgres")
        let said = message { _ = try ConfigBackup.restoreServiceSchemas(from: "/nonexistent.dump", schemas: ["engine"]) }

        XCTAssertTrue(said.contains("is not running"), said)
        XCTAssertTrue(calls.allSatisfy { $0.first == "inspect" }, "the database was touched: \(calls)")
    }

    func testASchemaTheAppDoesNotKnowIsRefused() {
        let said = message { _ = try ConfigBackup.restoreServiceSchemas(from: "/nonexistent.dump", schemas: ["public"]) }

        XCTAssertTrue(said.contains("does not restore"), said)
        XCTAssertTrue(calls.isEmpty, "the database was touched: \(calls)")
    }

    func testAFailedLoadSaysThePreviousRecordsAreBackOnlyWhenTheyAre() {
        loadFails = true
        var said = message { _ = try ConfigBackup.restoreServiceSchemas(from: "/nonexistent.dump", schemas: ["engine"]) }
        XCTAssertTrue(said.contains("the previous ones are back in place"), said)

        undoFails = true
        said = message { _ = try ConfigBackup.restoreServiceSchemas(from: "/nonexistent.dump", schemas: ["engine"]) }
        XCTAssertFalse(said.contains("back in place"), said)
        XCTAssertTrue(said.contains("could not be put back"), said)
        XCTAssertTrue(said.contains("_pre_restore_"), said)
        XCTAssertTrue(said.contains("cannot drop schema"), said)
    }

    func testNothingIsLoadedUnderAServiceThatWouldNotStop() {
        refuseStop = ["falconpulsar-copilot"]
        ConfigBackup.applyDatabaseWork(restore: ["engine", "copilot"], legacy: [], workDir: "/nonexistent")

        XCTAssertTrue(loads.isEmpty, "the dump was loaded under a running service")
        XCTAssertFalse(calls.contains { $0.last?.hasPrefix("ALTER SCHEMA") == true }, "a schema was set aside under a running service")
        XCTAssertEqual(ConfigBackup.lastImportDatabaseProblems.count, 1)
        XCTAssertTrue(ConfigBackup.lastImportDatabaseProblems[0].hasPrefix("stopping the services: docker stop falconpulsar-copilot"),
                      ConfigBackup.lastImportDatabaseProblems[0])
        XCTAssertEqual(ConfigBackup.lastImportErrorCount, 1)
        // The one that did stop is started again.
        XCTAssertTrue(calls.contains(["start", "falconpulsar-ai-engine"]))
        XCTAssertTrue(running.contains("falconpulsar-ai-engine"))
    }

    func testAServiceThatDoesNotStartAgainIsSaid() {
        refuseStart = ["falconpulsar-ai-engine"]
        ConfigBackup.applyDatabaseWork(restore: ["engine"], legacy: [], workDir: "/nonexistent")

        XCTAssertEqual(loads.count, 1)
        XCTAssertEqual(ConfigBackup.lastImportSetAside.count, 1)
        XCTAssertEqual(ConfigBackup.lastImportDatabaseProblems.count, 1)
        XCTAssertTrue(ConfigBackup.lastImportDatabaseProblems[0].hasPrefix("starting the services again: docker start falconpulsar-ai-engine"),
                      ConfigBackup.lastImportDatabaseProblems[0])
        XCTAssertEqual(ConfigBackup.lastImportErrorCount, 1)
    }

    func testAFailedLoadIsKeptInWordsAndTheServiceIsStartedAgain() {
        loadFails = true
        ConfigBackup.applyDatabaseWork(restore: ["engine"], legacy: ["copilot"], workDir: "/nonexistent")

        XCTAssertEqual(ConfigBackup.lastImportDatabaseProblems.count, 1)
        XCTAssertTrue(ConfigBackup.lastImportDatabaseProblems[0].hasPrefix("loading the records failed"),
                      ConfigBackup.lastImportDatabaseProblems[0])
        XCTAssertEqual(ConfigBackup.lastImportErrorCount, 1)
        // The backup from before the move is still handled: its schema is set aside.
        XCTAssertEqual(ConfigBackup.lastImportSetAside.count, 1)
        XCTAssertTrue(ConfigBackup.lastImportSetAside[0].hasPrefix("schema copilot_pre_restore_"), ConfigBackup.lastImportSetAside[0])
        XCTAssertTrue(running.contains("falconpulsar-ai-engine"))
        XCTAssertTrue(running.contains("falconpulsar-copilot"))
    }

    func testAStoppedDatabaseWithOnlyOlderRecordsIsSaid() {
        running.remove("falconpulsar-postgres")
        ConfigBackup.applyDatabaseWork(restore: [], legacy: ["engine"], workDir: "/nonexistent")

        XCTAssertEqual(ConfigBackup.lastImportDatabaseProblems.count, 1)
        XCTAssertTrue(ConfigBackup.lastImportDatabaseProblems[0].contains("the database is not running"),
                      ConfigBackup.lastImportDatabaseProblems[0])
        XCTAssertFalse(calls.contains { $0.first == "stop" })
    }

    func testAStaleSidecarThatCannotBeRemovedStopsTheRestore() throws {
        let fm = FileManager.default
        let dir = NSTemporaryDirectory() + "fp-sidecar-\(UUID().uuidString)"
        try fm.createDirectory(atPath: dir, withIntermediateDirectories: true)
        defer {
            try? fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: dir)
            try? fm.removeItem(atPath: dir)
        }
        let store = "\(dir)/store.db"
        for suffix in ["", "-wal", "-shm"] {
            XCTAssertTrue(fm.createFile(atPath: store + suffix, contents: Data("x".utf8)))
        }

        // A folder that cannot be written to keeps its files.
        try fm.setAttributes([.posixPermissions: 0o555], ofItemAtPath: dir)
        let said = message { try ConfigBackup.removeStaleSidecars(beside: store) }
        XCTAssertTrue(said.contains("store.db-wal"), said)
        XCTAssertTrue(fm.fileExists(atPath: store + "-wal"))

        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: dir)
        try ConfigBackup.removeStaleSidecars(beside: store)
        XCTAssertFalse(fm.fileExists(atPath: store + "-wal"))
        XCTAssertFalse(fm.fileExists(atPath: store + "-shm"))
        XCTAssertTrue(fm.fileExists(atPath: store))
        // With none there, nothing is wrong.
        try ConfigBackup.removeStaleSidecars(beside: store)
    }
}
