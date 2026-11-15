import XCTest

// Host-less logic test: Geometry.swift is compiled straight into this bundle.
final class GeometryTests: XCTestCase {
    func testHypotenuse() {
        XCTAssertEqual(Geometry.hypotenuse(3, 4), 5, accuracy: 1e-12)
    }

    func testFormatted() {
        XCTAssertEqual(Geometry.formatted(4, 4), "5.66")
    }
}
