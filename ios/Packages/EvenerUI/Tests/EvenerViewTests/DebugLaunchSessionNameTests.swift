import EvenerCore
import Testing
@testable import EvenerUI

struct DebugLaunchSessionNameTests {
    @Test func everyWayOfNamingASessionResolvesTheSameNames() {
        #expect(DebugLaunch.sessionRef(named: "transcript-rows") == DemoHub.transcriptRowsRef)
        #expect(DebugLaunch.sessionRef(named: "long") == DemoHub.ref(of: .long))
        #expect(DebugLaunch.sessionRef(named: "local:abc") == "local:abc")
    }
}
