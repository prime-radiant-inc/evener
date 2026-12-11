#!/usr/bin/env swift
// Renders the Evener app icon into the asset catalog.
//
// The mark is two level bars, the equals sign, with the upper bar giving up
// its trailing end to an amber dot: the "needs you" signal.

import CoreGraphics
import Foundation
import ImageIO
import UniformTypeIdentifiers

let usage = """
    Usage: swift ios/scripts/render-app-icon.swift [OUTPUT_DIR]

    Writes AppIcon.png, AppIcon-Dark.png and AppIcon-Tinted.png (1024x1024)
    into OUTPUT_DIR, which defaults to
    ios/App/Assets.xcassets/AppIcon.appiconset next to this script.

    Exit status: 0 on success, 1 if a file cannot be written, 2 on bad usage.
    """

let arguments = Array(CommandLine.arguments.dropFirst())
if arguments.contains("-h") || arguments.contains("--help") {
    print(usage)
    exit(0)
}
guard arguments.count <= 1 else {
    FileHandle.standardError.write(Data("render-app-icon: expected at most one argument\n\(usage)\n".utf8))
    exit(2)
}

let scriptURL = URL(fileURLWithPath: #filePath)
let defaultOutput = scriptURL
    .deletingLastPathComponent()
    .deletingLastPathComponent()
    .appendingPathComponent("App/Assets.xcassets/AppIcon.appiconset")
let outputDirectory = arguments.first.map { URL(fileURLWithPath: $0) } ?? defaultOutput

let side: CGFloat = 1024
let colorSpace = CGColorSpace(name: CGColorSpace.sRGB)!

func color(_ hex: UInt32, alpha: CGFloat = 1) -> CGColor {
    CGColor(
        colorSpace: colorSpace,
        components: [
            CGFloat((hex >> 16) & 0xFF) / 255,
            CGFloat((hex >> 8) & 0xFF) / 255,
            CGFloat(hex & 0xFF) / 255,
            alpha,
        ])!
}

enum Variant: String {
    case standard = "AppIcon.png"
    case dark = "AppIcon-Dark.png"
    case tinted = "AppIcon-Tinted.png"
}

func render(_ variant: Variant) -> CGImage {
    // The standard icon carries its own ink field and must be opaque. The
    // dark and tinted variants are foreground art only; the system supplies
    // the backdrop.
    let alpha: CGImageAlphaInfo = variant == .standard ? .noneSkipLast : .premultipliedLast
    let context = CGContext(
        data: nil, width: Int(side), height: Int(side), bitsPerComponent: 8, bytesPerRow: 0,
        space: colorSpace, bitmapInfo: alpha.rawValue)!

    if variant == .standard {
        let gradient = CGGradient(
            colorsSpace: colorSpace,
            colors: [color(0x23272E), color(0x0B0C0E)] as CFArray,
            locations: [0, 1])!
        context.drawLinearGradient(
            gradient, start: CGPoint(x: 0, y: side), end: CGPoint(x: 0, y: 0), options: [])
    }

    let paper = variant == .tinted ? color(0xFFFFFF) : color(0xF6F7F9)
    let signal = variant == .tinted ? color(0xFFFFFF, alpha: 0.62) : color(0xF59E0B)

    // Geometry, in a 1024 box with the origin at the bottom left.
    let barHeight: CGFloat = 116
    let gap: CGFloat = 108
    let markWidth: CGFloat = 548
    let left = (side - markWidth) / 2
    let lowerY = (side - (2 * barHeight + gap)) / 2
    let upperY = lowerY + barHeight + gap
    let dotGap: CGFloat = 46
    let upperWidth = markWidth - barHeight - dotGap

    func capsule(x: CGFloat, y: CGFloat, width: CGFloat) -> CGPath {
        CGPath(
            roundedRect: CGRect(x: x, y: y, width: width, height: barHeight),
            cornerWidth: barHeight / 2, cornerHeight: barHeight / 2, transform: nil)
    }

    context.setFillColor(paper)
    context.addPath(capsule(x: left, y: lowerY, width: markWidth))
    context.addPath(capsule(x: left, y: upperY, width: upperWidth))
    context.fillPath()

    context.setFillColor(signal)
    context.fillEllipse(
        in: CGRect(x: left + markWidth - barHeight, y: upperY, width: barHeight, height: barHeight))

    return context.makeImage()!
}

do {
    try FileManager.default.createDirectory(at: outputDirectory, withIntermediateDirectories: true)
} catch {
    FileHandle.standardError.write(Data("render-app-icon: cannot create \(outputDirectory.path): \(error.localizedDescription)\n".utf8))
    exit(1)
}

for variant in [Variant.standard, .dark, .tinted] {
    let url = outputDirectory.appendingPathComponent(variant.rawValue)
    guard
        let destination = CGImageDestinationCreateWithURL(
            url as CFURL, UTType.png.identifier as CFString, 1, nil)
    else {
        FileHandle.standardError.write(Data("render-app-icon: cannot open \(url.path) for writing\n".utf8))
        exit(1)
    }
    CGImageDestinationAddImage(destination, render(variant), nil)
    guard CGImageDestinationFinalize(destination) else {
        FileHandle.standardError.write(Data("render-app-icon: failed to write \(url.path)\n".utf8))
        exit(1)
    }
    print("wrote \(url.path)")
}
