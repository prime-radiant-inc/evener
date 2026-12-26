extension String {
    /// The app ships one language, so a localized string is its own key.
    init(localized key: String) { self = key }
}
