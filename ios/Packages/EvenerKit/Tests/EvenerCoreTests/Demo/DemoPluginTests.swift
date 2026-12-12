import AppWireTypes
import Testing
@testable import EvenerCore

@Suite(.timeLimit(.minutes(1)))
struct DemoPluginTests {
    @Test func marketplaceAndPluginMutationsAreReflectedInTheNextInventoryRead() async throws {
        let hub = try await DemoHarness()
        let client = hub.client
        let market = try #require(try await client.call(.evenerMarketplaceList, NoParams()).marketplaces.first)
        let catalog = try await client.call(.evenerMarketplaceBrowse, MarketplaceBrowseParams(name: market.name))
        let inventory = try await client.call(.evenerPluginList, NoParams()).plugins
        let available = try #require(catalog.plugins.first { candidate in
            !inventory.contains { $0.plugin == candidate.name && $0.marketplace == market.name }
        })
        let target = PluginRefParams(plugin: available.name, marketplace: market.name)
        _ = try await client.call(.evenerPluginInstall, target)
        let disabled = try await client.call(.evenerPluginDisable, target)
        #expect(disabled.plugins.first { $0.plugin == available.name && $0.marketplace == market.name }?.enabled == false)
        let renamed = "second-market"
        _ = try await client.call(.evenerMarketplaceEdit, MarketplaceEditParams(name: market.name, newName: renamed))
        let rebound = PluginRefParams(plugin: target.plugin, marketplace: renamed)
        let enabled = try await client.call(.evenerPluginEnable, rebound)
        #expect(enabled.plugins.first { $0.plugin == rebound.plugin && $0.marketplace == renamed }?.enabled == true)
        _ = try await client.call(.evenerPluginRemove, rebound)
        let remaining = try await client.call(.evenerPluginList, NoParams()).plugins
        #expect(!remaining.contains { $0.plugin == rebound.plugin && $0.marketplace == renamed })
    }
}
