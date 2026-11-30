#!/usr/bin/env ruby
# Adds the generated-only EvenerQualificationUITests and EvenerShareExtensionTests
# targets to a prebuilt Evener project: one UI-test bundle whose only source is
# the repository's EvenerQualificationUITests.swift, and one unit-test bundle
# that compiles the real share extension staging pipeline beside its tests,
# plus shared-scheme test actions so the Evener scheme runs them under
# `xcodebuild test`. Idempotent: a project that already carries a target and
# its scheme entry is left untouched. The generated project is disposable
# output; the sources themselves live in the repository, outside ignored
# directories.
#
# Run from mobile-native after prebuild:
#   bundle exec ruby ../scripts/native/ios/add-ui-test-target.rb ios/Evener.xcodeproj

require "xcodeproj"

project_path = ARGV[0]
if project_path.nil? || !File.directory?(project_path)
	abort "usage: add-ui-test-target.rb PATH_TO_GENERATED_XCODEPROJ"
end

source_path = File.expand_path("EvenerQualificationUITests.swift", __dir__)
unless File.file?(source_path)
	abort "missing UI test source at #{source_path}"
end

share_source_path = File.expand_path("../../../mobile-native/targets/share/ShareViewController.swift", __dir__)
unless File.file?(share_source_path)
	abort "missing share extension source at #{share_source_path}"
end

unit_source_path = File.expand_path("EvenerShareExtensionTests.swift", __dir__)
unless File.file?(unit_source_path)
	abort "missing share extension unit test source at #{unit_source_path}"
end

ui_target_name = "EvenerQualificationUITests"
unit_target_name = "EvenerShareExtensionTests"
project = Xcodeproj::Project.open(project_path)
project_dir = Pathname.new(File.expand_path(project_path)).parent

if project.targets.any? { |existing| existing.name == ui_target_name }
	puts "#{ui_target_name} target already present"
else
	app = project.targets.find { |existing| existing.name == "Evener" }
	target = project.new_target(:ui_test_bundle, ui_target_name, :ios, app.deployment_target)
	target.build_configurations.each do |config|
		config.build_settings["PRODUCT_BUNDLE_IDENTIFIER"] = "com.primeradiant.evener.native.QualificationUITests"
		# The UI-test bundle drives the app under test by name; the run's
		# xctestrun carries the built app the build runner already produced.
		config.build_settings["TEST_TARGET_NAME"] = "Evener"
		config.build_settings["PRODUCT_NAME"] = "$(TARGET_NAME)"
		config.build_settings["GENERATE_INFOPLIST_FILE"] = "YES"
		config.build_settings["SWIFT_VERSION"] = "5.0"
		config.build_settings["TARGETED_DEVICE_FAMILY"] = "1"
	end
	source_ref = Pathname.new(source_path).relative_path_from(project_dir).to_s
	file = project.main_group.new_file(source_ref)
	target.source_build_phase.add_file_reference(file)
	puts "added #{ui_target_name} target with #{source_ref}"
end

if project.targets.any? { |existing| existing.name == unit_target_name }
	puts "#{unit_target_name} target already present"
else
	app = project.targets.find { |existing| existing.name == "Evener" }
	target = project.new_target(:unit_test_bundle, unit_target_name, :ios, app.deployment_target)
	target.build_configurations.each do |config|
		config.build_settings["PRODUCT_BUNDLE_IDENTIFIER"] = "com.primeradiant.evener.native.ShareExtensionTests"
		# No TEST_HOST: the pipeline is a pure function over provider inputs,
		# so the bundle runs as a standalone logic test on the simulator.
		config.build_settings["PRODUCT_NAME"] = "$(TARGET_NAME)"
		config.build_settings["GENERATE_INFOPLIST_FILE"] = "YES"
		config.build_settings["SWIFT_VERSION"] = "5.0"
		config.build_settings["TARGETED_DEVICE_FAMILY"] = "1"
		config.build_settings["LD_RUNPATH_SEARCH_PATHS"] = "$(inherited) @executable_path/Frameworks @loader_path/Frameworks"
	end
	# The unit bundle compiles the extension's staging pipeline beside its
	# tests, so the tests run the exact production code without a test host.
	[share_source_path, unit_source_path].each do |path|
		ref = Pathname.new(path).relative_path_from(project_dir).to_s
		file = project.main_group.new_file(ref)
		target.source_build_phase.add_file_reference(file)
	end
	puts "added #{unit_target_name} target"
end
project.save

scheme_path = File.join(project_path, "xcshareddata", "xcschemes", "Evener.xcscheme")
unless File.file?(scheme_path)
	abort "no shared Evener scheme at #{scheme_path}; prebuild must generate it first"
end
scheme = Xcodeproj::XCScheme.new(scheme_path)
scheme_changed = false
[ui_target_name, unit_target_name].each do |target_name|
	listed = scheme.test_action.testables.any? do |testable|
		testable.buildable_references.any? { |reference| reference.buildable_name == "#{target_name}.xctest" }
	end
	if listed
		puts "scheme already lists #{target_name}"
	else
		scheme.add_test_target(project.targets.find { |existing| existing.name == target_name })
		scheme_changed = true
		puts "scheme now lists #{target_name}"
	end
end
scheme.save! if scheme_changed
