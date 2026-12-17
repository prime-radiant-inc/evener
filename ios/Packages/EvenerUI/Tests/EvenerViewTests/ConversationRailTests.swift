import SwiftUI
import Testing
@testable import EvenerUI

@Suite struct ConversationRailTests {
    @Test func eitherSideWithTheRailWidthCounts() {
        #expect(ConversationRail.sitsBeside(EdgeInsets(top: 0, leading: 84, bottom: 0, trailing: 0)))
        #expect(ConversationRail.sitsBeside(EdgeInsets(top: 0, leading: 0, bottom: 0, trailing: 84)))
        #expect(ConversationRail.sitsBeside(EdgeInsets(top: 0, leading: 84, bottom: 0, trailing: 84)))
    }

    @Test func aPhoneNotchIsNotARail() {
        #expect(!ConversationRail.sitsBeside(EdgeInsets(top: 0, leading: 62, bottom: 0, trailing: 0)))
        #expect(!ConversationRail.sitsBeside(EdgeInsets(top: 0, leading: 0, bottom: 0, trailing: 62)))
        #expect(!ConversationRail.sitsBeside(EdgeInsets()))
    }
}
