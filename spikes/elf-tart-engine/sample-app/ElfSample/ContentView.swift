import SwiftUI

struct ContentView: View {
    @State private var side = 3.0

    var body: some View {
        VStack(spacing: 16) {
            Text("Elf Sample")
                .font(.largeTitle)
            Text(Geometry.formatted(side, 4))
                .font(.system(size: 48, weight: .bold, design: .monospaced))
                .accessibilityIdentifier("result")
            Button("Grow") { side += 1 }
                .accessibilityIdentifier("grow")
        }
        .padding(40)
        .frame(minWidth: 420, minHeight: 280)
        .background(Color.orange.opacity(0.35))
    }
}
