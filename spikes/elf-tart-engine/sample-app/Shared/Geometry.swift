import Foundation
import RealModule

/// The sample's one piece of logic, compiled into the app and into the
/// host-less unit test bundle. It uses swift-numerics so the build needs a
/// SwiftPM resolve.
enum Geometry {
    static let scale = 1.0
    /// Bumped by scripts/s6-xcode.sh to make each gate commit a real change.
    static let revision = 0

    static func hypotenuse(_ a: Double, _ b: Double) -> Double {
        Double.hypot(a, b) * scale
    }

    static func formatted(_ a: Double, _ b: Double) -> String {
        String(format: "%.2f", hypotenuse(a, b))
    }
}
