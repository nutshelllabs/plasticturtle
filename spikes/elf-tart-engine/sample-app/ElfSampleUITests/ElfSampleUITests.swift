import XCTest

final class ElfSampleUITests: XCTestCase {
    func testGrowUpdatesResult() {
        let app = XCUIApplication()
        app.launch()
        let result = app.staticTexts["result"]
        XCTAssertTrue(result.waitForExistence(timeout: 30))
        XCTAssertEqual(result.value as? String ?? result.label, "5.00")
        app.buttons["grow"].click()
        let grown = NSPredicate(format: "label == '5.66' OR value == '5.66'")
        expectation(for: grown, evaluatedWith: result)
        waitForExpectations(timeout: 10)
    }
}
