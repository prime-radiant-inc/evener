import AppWireTypes
import Testing
@testable import EvenerCore

/// The model picker's groups: recently used models first, then each
/// provider's models in the hub's order, narrowed by a search.
struct ModelGroupsTests {
    private func model(_ provider: String, _ name: String, display: String = "", efforts: [String] = []) -> ModelDescriptor {
        ModelDescriptor(provider: provider, model: name, displayName: display, reasoningEffortLevels: efforts)
    }

    private var listed: [ModelDescriptor] {
        [
            model("meridian", "large", display: "Meridian Large", efforts: ["low", "high"]),
            model("kestrel", "code", display: "Kestrel Code"),
            model("meridian", "swift", display: "Meridian Swift"),
            model("argon", "mini", display: "Argon Mini"),
        ]
    }

    @Test func providersKeepTheHubsOrderAndTheirModelsTheirs() {
        let groups = ModelGroups(models: listed, recent: [])
        #expect(groups.providers.map(\.provider) == ["meridian", "kestrel", "argon"])
        #expect(groups.providers[0].models.map(\.model) == ["large", "swift"])
        #expect(groups.recent.isEmpty)
    }

    @Test func qualifiedSearchDistinguishesInstancesServingTheSameModel() {
        let home = model("home", "vendor/model")
        let work = model("work", "vendor/model")
        let groups = ModelGroups(models: [home, work], recent: [home, work], matching: "work/vendor/model")
        #expect(groups.providers.flatMap(\.models) == [work])
        #expect(groups.recent == [work])
    }

    @Test func diagnosisOnlyProvidersRemainVisibleAndCannotBeChosen() {
        let diagnostic = ModelListDiagnostic(provider: "unreachable", message: "E_CONN")
        let groups = ModelGroups(models: listed, recent: [], diagnostics: [diagnostic], matching: "UNREACHABLE")
        #expect(!groups.isEmpty)
        #expect(groups.providers.isEmpty && groups.recent.isEmpty)
        #expect(groups.diagnostics == [diagnostic])
        #expect(ModelGroups(models: [], recent: [], diagnostics: [diagnostic], matching: "other").isEmpty)
    }

    @Test func theSnapshotProfileQualifiesABareModelWithoutGuessingAnInstance() {
        var thread = ThreadModel(ref: "local:t", threadId: "t", lastFrameAt: .distantPast)
        thread.modelProvider = "vendor/model"
        thread.model = "vendor/model"
        #expect(thread.catalogModelID == "vendor/model")
        thread.modelProfile = "account"
        #expect(thread.catalogModelID == "account/vendor/model")
        thread.modelProvider = "account"
        thread.modelProfile = nil
        #expect(thread.catalogModelID == "account/vendor/model")
    }

    @Test func theLiveModelIdentityBeatsTheBoardNameWhichRemainsTheFallback() {
        var thread = ThreadModel(ref: "local:t", threadId: "t", lastFrameAt: .distantPast)
        thread.modelProvider = "meridian"
        thread.model = "swift"
        #expect(thread.displayModelName(catalog: nil, boardName: "Meridian Large") == "swift")

        let catalog = ModelListResponse(data: listed)
        #expect(thread.displayModelName(catalog: catalog, boardName: "Old Board Name") == "Meridian Swift")

        thread.modelProvider = ""
        thread.model = ""
        #expect(thread.displayModelName(catalog: catalog, boardName: "Meridian Large") == "Meridian Large")
        #expect(thread.displayModelName(catalog: nil, boardName: "  ") == nil)
    }

    @Test func aQualifiedCommandBeatsAnotherModelsBareID() {
        let alpha = model("alpha", "tiny")
        let beta = model("beta", "alpha/tiny")
        let third = model("gamma", "tiny")
        let catalog = ModelListResponse(data: [alpha, beta, third])
        #expect(catalog.model(named: "alpha/tiny") == alpha)
        #expect(catalog.model(named: "beta/alpha/tiny") == beta)
        #expect(catalog.model(named: "tiny") == nil)
    }

    @Test func recentModelsComeFirstAsTheHubListsThem() {
        // The recent copy lacks the efforts; the listed one is what is chosen.
        let groups = ModelGroups(models: listed, recent: [model("argon", "mini"), model("meridian", "large")])
        #expect(groups.recent.map(\.model) == ["mini", "large"])
        #expect(groups.recent[1].reasoningEffortLevels == ["low", "high"])
    }

    @Test func aRecentModelTheHostDoesNotOfferIsLeftOut() {
        let groups = ModelGroups(models: listed, recent: [model("gone", "old"), model("kestrel", "code")])
        #expect(groups.recent.map(\.model) == ["code"])
    }

    @Test func aSearchMatchesNameModelOrProviderAndDropsEmptyGroups() {
        let recent = [model("kestrel", "code")]
        let byName = ModelGroups(models: listed, recent: recent, matching: "swi")
        #expect(byName.recent.isEmpty)
        #expect(byName.providers.map(\.provider) == ["meridian"])
        #expect(byName.providers[0].models.map(\.model) == ["swift"])

        let byProvider = ModelGroups(models: listed, recent: recent, matching: "KESTREL")
        #expect(byProvider.recent.map(\.model) == ["code"])
        #expect(byProvider.providers.map(\.provider) == ["kestrel"])

        let blank = ModelGroups(models: listed, recent: recent, matching: "  ")
        #expect(blank.providers.count == 3)

        #expect(ModelGroups(models: listed, recent: recent, matching: "zzz").isEmpty)
    }
}
