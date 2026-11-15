import AppKit
import XCTest
@testable import ElfSample

// App-hosted test: runs inside ElfSample.app (TEST_HOST).
final class HostedTests: XCTestCase {
    func testRunsInsideTheApp() {
        XCTAssertEqual(Bundle.main.bundleIdentifier, "dev.elf.spike.ElfSample")
        XCTAssertNotNil(NSApplication.shared)
        XCTAssertEqual(Geometry.formatted(3, 4), "5.00")
    }
}
