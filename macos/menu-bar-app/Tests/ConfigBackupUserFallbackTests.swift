// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

import Foundation
import XCTest
@testable import FalconPulsarMenuBar

/// Users created one by one, when the backup's complete bundle is missing or
/// refused. Core refuses an account with no password or one shorter than
/// eight characters, and answers an account that exists with 400.
final class ConfigBackupUserFallbackTests: XCTestCase {
    func testAUserGetsALongRandomPasswordAndMustChangeIt() throws {
        let entry: [String: Any] = ["username": "operator-one", "email": "one@example.com"]
        let first = ConfigBackup.userForCreate(entry)
        let second = ConfigBackup.userForCreate(entry)
        let one = try XCTUnwrap(first["password"] as? String)
        let two = try XCTUnwrap(second["password"] as? String)
        XCTAssertGreaterThanOrEqual(one.count, 24)
        XCTAssertNotEqual(one, two, "two accounts were given the same password")
        XCTAssertEqual(first["must_change_password"] as? Bool, true)
        XCTAssertEqual(first["username"] as? String, "operator-one")
        XCTAssertEqual(first["email"] as? String, "one@example.com")
        XCTAssertNil(entry["password"])
    }

    func testAnAccountThatIsThereIsNotAFailure() {
        XCTAssertEqual(ConfigBackup.userCreateOutcome(status: 201, body: "{}"), .created)
        XCTAssertEqual(ConfigBackup.userCreateOutcome(status: 400, body: #"{"error":"Username already exists"}"#), .alreadyThere)
        XCTAssertEqual(ConfigBackup.userCreateOutcome(status: 409, body: ""), .alreadyThere)
        XCTAssertEqual(ConfigBackup.userCreateOutcome(status: 400, body: #"{"error":"Password must be at least 8 characters"}"#), .refused)
        XCTAssertEqual(ConfigBackup.userCreateOutcome(status: 0, body: ""), .refused)
    }
}
