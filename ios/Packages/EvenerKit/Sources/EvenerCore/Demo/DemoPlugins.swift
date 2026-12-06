import AppWireTypes
import Foundation

/// An in-memory host inventory. Browsing and installing demo plugins never fetches code.
final class DemoPlugins {
    private var markets = [MarketplaceEntry(name: "harbor", source: MarketplaceSourceInput(kind: "github", repo: "harbor/tools"))]
    private var catalog = ["harbor": [
        MarketplaceCatalogPlugin(name: "release-check", description: "Review release notes and test coverage."),
        MarketplaceCatalogPlugin(name: "trace-review", description: "Read and summarize a dispatch trace."),
    ]]
    private var plugins = [PluginEntry(plugin: "release-check", marketplace: "harbor", version: "1.0", enabled: true,
                                       installPath: "/plugins/release-check", updateAvailable: true)]

    func answer(_ method: String, params: JSONValue?, id: JSONValue) throws -> String? {
        func serve<P: Codable, R: Codable>(_ handle: WireMethod<P, R>, _ action: (P) throws -> R) throws -> String? {
            guard method == handle.name else { return nil }
            let result = try action(DemoWire.decode(P.self, from: params))
            return DemoWire.text(DemoResultFrame(id: id, result: result))
        }
        func installed(_ target: PluginRefParams) throws -> Int {
            guard let index = plugins.firstIndex(where: { $0.plugin == target.plugin && $0.marketplace == target.marketplace })
            else { throw DemoWireError.resourceNotFound(target.plugin) }
            return index
        }
        func registered(_ name: String) throws -> Int {
            guard let index = markets.firstIndex(where: { $0.name == name }) else { throw DemoWireError.resourceNotFound(name) }
            return index
        }
        func pluginList() -> PluginListResponse { PluginListResponse(plugins: plugins) }
        func marketList() -> MarketplaceListResponse { MarketplaceListResponse(marketplaces: markets) }

        if let answer = try serve(.evenerPluginList, { _ in pluginList() }) { return answer }
        if let answer = try serve(.evenerPluginCheckUpdates, { _ in pluginList() }) { return answer }
        if let answer = try serve(.evenerMarketplaceList, { _ in marketList() }) { return answer }
        if let answer = try serve(.evenerMarketplaceBrowse, { request in
            _ = try registered(request.name)
            return MarketplaceBrowseResponse(name: request.name, plugins: catalog[request.name] ?? [])
        }) { return answer }
        if let answer = try serve(.evenerMarketplaceRefresh, { request in
            _ = try registered(request.name)
            return marketList()
        }) { return answer }
        if let answer = try serve(.evenerMarketplaceAdd, { request in
            let name = request.name.isEmpty ? "marketplace-\(markets.count + 1)" : request.name
            guard !markets.contains(where: { $0.name == name }) else { throw DemoWireError.invalidParams(name) }
            markets.append(MarketplaceEntry(name: name, source: request.source))
            return marketList()
        }) { return answer }
        if let answer = try serve(.evenerMarketplaceEdit, { request in
            let index = try registered(request.name)
            if !request.newName.isEmpty, request.newName != request.name {
                guard !markets.contains(where: { $0.name == request.newName }) else { throw DemoWireError.invalidParams(request.newName) }
                markets[index].name = request.newName
                catalog[request.newName] = catalog.removeValue(forKey: request.name)
                for i in plugins.indices where plugins[i].marketplace == request.name { plugins[i].marketplace = request.newName }
            }
            if let source = request.source { markets[index].source = source }
            return marketList()
        }) { return answer }
        if let answer = try serve(.evenerMarketplaceRemove, { request in
            let index = try registered(request.name)
            markets.remove(at: index)
            catalog[request.name] = nil
            return marketList()
        }) { return answer }
        if let answer = try serve(.evenerPluginInstall, { target in
            guard catalog[target.marketplace]?.contains(where: { $0.name == target.plugin }) == true else {
                throw DemoWireError.resourceNotFound(target.plugin)
            }
            if (try? installed(target)) == nil {
                plugins.append(PluginEntry(plugin: target.plugin, marketplace: target.marketplace, version: "2.0", enabled: true,
                                           installPath: "/plugins/\(target.plugin)"))
            }
            return pluginList()
        }) { return answer }
        if let answer = try serve(.evenerPluginRemove, { target in
            plugins.remove(at: try installed(target))
            return pluginList()
        }) { return answer }
        if let answer = try serve(.evenerPluginEnable, { target in
            plugins[try installed(target)].enabled = true
            return pluginList()
        }) { return answer }
        if let answer = try serve(.evenerPluginDisable, { target in
            plugins[try installed(target)].enabled = false
            return pluginList()
        }) { return answer }
        if let answer = try serve(.evenerPluginSetAutoUpgrade, { params in
            plugins[try installed(PluginRefParams(plugin: params.plugin, marketplace: params.marketplace))].autoUpgrade = params.autoUpgrade
            return pluginList()
        }) { return answer }
        if let answer = try serve(.evenerPluginUpgrade, { target in
            let index = try installed(target)
            plugins[index].version = "2.0"
            plugins[index].updateAvailable = false
            return pluginList()
        }) { return answer }
        return try serve(.evenerPluginComponents, { request in
            PluginComponentsResponse(results: request.targets.map { target in
                PluginComponentsResult(plugin: target.plugin, marketplace: target.marketplace, path: target.path,
                                       components: PluginComponents(skills: [target.plugin]))
            })
        })
    }
}
