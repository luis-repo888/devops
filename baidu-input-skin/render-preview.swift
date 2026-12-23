// 按皮肤目录里的 ini 和 @2x 图合成效果图，打包前先看样子；文字排布是模拟的，以真机为准。
import AppKit

let scale: CGFloat = 2
let canvasSize = CGSize(width: 380, height: 220)
let candidates = ["你好", "拟好", "你", "呢", "尼"]
let numberGap: CGFloat = 4
let cellPadding: CGFloat = 4
let cellSpacing: CGFloat = 6
let cellRadius: CGFloat = 4
let arrowSide: CGFloat = 12
let arrowAreaWidth: CGFloat = 44

// 真机截图量出的箭头位置：两个 inset 是箭头图左边到右边框的距离。
let boxRightInset: CGFloat = 8
let leftArrowInset: CGFloat = 40
let rightArrowInset: CGFloat = 23
let arrowCenterOffset: CGFloat = 1

// 百度 6.1 真机量出的排布，对应 16 号字：窗口比背景图矮 8.5 点，选中块从上边距往上 4 点开始。
let windowHeightOffset: CGFloat = -8.5
let cellTopOffset: CGFloat = -4
let cellHeight: CGFloat = 26

typealias Section = [String: String]

struct Skin {
    let directory: URL

    func loadConfig(_ name: String) throws -> [String: Section] {
        let text = try String(contentsOf: directory.appendingPathComponent(name), encoding: .utf8)
        var sections: [String: Section] = [:]
        var currentSection = ""

        for rawLine in text.replacingOccurrences(of: "\u{FEFF}", with: "").components(separatedBy: .newlines) {
            let line = rawLine.components(separatedBy: "//")[0].trimmingCharacters(in: .whitespaces)
            if line.hasPrefix("["), let end = line.firstIndex(of: "]") {
                currentSection = String(line[line.index(after: line.startIndex)..<end])
                continue
            }

            let parts = line.split(separator: "=", maxSplits: 1)
            guard parts.count == 2 else { continue }
            let key = parts[0].trimmingCharacters(in: .whitespaces)
            sections[currentSection, default: [:]][key] = parts[1].trimmingCharacters(in: .whitespaces)
        }
        return sections
    }

    func loadImage(_ name: String) -> CGImage {
        let url = directory.appendingPathComponent("\(name)@2x.png")
        return NSBitmapImageRep(data: try! Data(contentsOf: url))!.cgImage!
    }
}

func number(_ section: Section, _ key: String) -> CGFloat {
    CGFloat(Double(section[key] ?? "") ?? 0)
}

func color(_ section: Section, _ key: String) -> NSColor {
    let value = Int(section[key] ?? "", radix: 16) ?? 0
    return NSColor(
        srgbRed: CGFloat(value >> 16 & 0xFF) / 255, green: CGFloat(value >> 8 & 0xFF) / 255,
        blue: CGFloat(value & 0xFF) / 255, alpha: 1)
}

func makeText(_ text: String, _ section: Section, prefix: String, colorKey: String) -> NSAttributedString {
    let size = number(section, "\(prefix)_SIZE")
    let isBold = section["\(prefix)_BOLD"] == "1"
    let font =
        NSFont(name: section["\(prefix)_NAME"] ?? "", size: size)
        ?? NSFont.systemFont(ofSize: size, weight: isBold ? .semibold : .regular)
    return NSAttributedString(
        string: text, attributes: [.font: font, .foregroundColor: color(section, colorKey)])
}

func drawImage(_ image: CGImage, in rect: CGRect) {
    NSImage(cgImage: image, size: rect.size).draw(
        in: rect, from: .zero, operation: .sourceOver, fraction: 1, respectFlipped: true, hints: nil)
}

func drawNinePatch(_ image: CGImage, source: CGRect, inner: CGRect, in target: CGRect) {
    let sourceX = [source.minX, inner.minX, inner.maxX, source.maxX]
    let sourceY = [source.minY, inner.minY, inner.maxY, source.maxY]
    let targetX = [
        target.minX, target.minX + inner.minX - source.minX,
        target.maxX - (source.maxX - inner.maxX), target.maxX,
    ]
    let targetY = [
        target.minY, target.minY + inner.minY - source.minY,
        target.maxY - (source.maxY - inner.maxY), target.maxY,
    ]

    for row in 0..<3 {
        for column in 0..<3 {
            let crop = CGRect(
                x: sourceX[column] * scale, y: sourceY[row] * scale,
                width: (sourceX[column + 1] - sourceX[column]) * scale,
                height: (sourceY[row + 1] - sourceY[row]) * scale)
            guard let piece = image.cropping(to: crop) else { continue }
            let rect = CGRect(
                x: targetX[column], y: targetY[row],
                width: targetX[column + 1] - targetX[column], height: targetY[row + 1] - targetY[row])
            drawImage(piece, in: rect)
        }
    }
}

func drawCentered(_ text: NSAttributedString, x: CGFloat, centerY: CGFloat) {
    text.draw(at: CGPoint(x: x, y: centerY - text.size().height / 2))
}

func cellTexts(_ index: Int, _ section: Section) -> (number: NSAttributedString, word: NSAttributedString) {
    let isSelected = index == 0
    let separator = section["NUMBER_SEP"] == "SPACE" ? "" : section["NUMBER_SEP"] ?? ""
    return (
        makeText(
            "\(index + 1)\(separator)", section, prefix: "FONT_NUMBER",
            colorKey: isSelected ? "FONT_NUMBER_HIGHLIGHT" : "FONT_NUMBER"),
        makeText(
            candidates[index], section, prefix: "FONT",
            colorKey: isSelected ? "FONT_COLOR_HIGHLIGHT" : "FONT_COLOR_NORMAL")
    )
}

func cellWidth(_ texts: (number: NSAttributedString, word: NSAttributedString)) -> CGFloat {
    cellPadding * 2 + texts.number.size().width + numberGap + texts.word.size().width
}

func windowWidth(_ section: Section) -> CGFloat {
    var width = number(section, "MARGIN_L") + number(section, "MARGIN_R") + arrowAreaWidth - cellPadding
    for index in candidates.indices {
        width += cellWidth(cellTexts(index, section)) + cellSpacing
    }
    // 小数宽度会让九宫格拼接处露出细缝。
    return width.rounded(.up)
}

func drawCandidates(_ skin: Skin, _ section: Section, origin: CGPoint, centerY: CGFloat, width: CGFloat) {
    var x = origin.x + number(section, "MARGIN_L") - cellPadding

    for index in candidates.indices {
        let texts = cellTexts(index, section)
        let cell = CGRect(x: x, y: centerY - cellHeight / 2, width: cellWidth(texts), height: cellHeight)
        if index == 0 {
            color(section, "BACK_COLOR").setFill()
            NSBezierPath(roundedRect: cell, xRadius: cellRadius, yRadius: cellRadius).fill()

        }

        drawCentered(texts.number, x: x + cellPadding, centerY: centerY)
        drawCentered(texts.word, x: x + cellPadding + texts.number.size().width + numberGap, centerY: centerY)
        x += cell.width + cellSpacing
    }

    let boxRight = origin.x + width - boxRightInset
    let arrowY = centerY + arrowCenterOffset - arrowSide / 2
    drawImage(
        skin.loadImage("left_disable"),
        in: CGRect(x: boxRight - leftArrowInset, y: arrowY, width: arrowSide, height: arrowSide))
    drawImage(
        skin.loadImage("right_normal"),
        in: CGRect(x: boxRight - rightArrowInset, y: arrowY, width: arrowSide, height: arrowSide))
}

func innerRect(_ section: Section) -> CGRect {
    CGRect(
        x: number(section, "SOURCE_INNER_X"), y: number(section, "SOURCE_INNER_Y"),
        width: number(section, "SOURCE_INNER_W"), height: number(section, "SOURCE_INNER_H"))
}

func drawSingleWindow(_ skin: Skin, at origin: CGPoint) throws {
    let section = try skin.loadConfig("single.ini")["CANDIDATE"]!
    let image = skin.loadImage("bg_single")
    let source = CGRect(x: 0, y: 0, width: CGFloat(image.width) / scale, height: CGFloat(image.height) / scale)
    let width = windowWidth(section)
    let height = source.height + windowHeightOffset
    let cellCenterY = number(section, "MARGIN_T") + cellTopOffset + cellHeight / 2

    drawNinePatch(
        image, source: source, inner: innerRect(section),
        in: CGRect(x: origin.x, y: origin.y, width: width, height: height))
    drawCandidates(skin, section, origin: origin, centerY: origin.y + cellCenterY, width: width)
}

func drawInputField(at origin: CGPoint) {
    let field = CGRect(x: origin.x, y: origin.y, width: 290, height: 34)
    NSColor.white.setFill()
    NSBezierPath(roundedRect: field, xRadius: 6, yRadius: 6).fill()

    let text = NSMutableAttributedString(
        string: "今天 ", attributes: [.font: NSFont.systemFont(ofSize: 15), .foregroundColor: NSColor.black])
    text.append(
        NSAttributedString(
            string: "ni hao",
            attributes: [
                .font: NSFont.systemFont(ofSize: 15), .foregroundColor: NSColor.black,
                .underlineStyle: NSUnderlineStyle.single.rawValue,
            ]))
    text.draw(at: CGPoint(x: origin.x + 10, y: origin.y + 8))
}

guard CommandLine.arguments.count == 3 else {
    FileHandle.standardError.write(Data("usage: render-preview <skin-dir> <output.png>\n".utf8))
    exit(2)
}

let skin = Skin(directory: URL(fileURLWithPath: CommandLine.arguments[1]))

let bitmap = CGContext(
    data: nil, width: Int(canvasSize.width * scale), height: Int(canvasSize.height * scale),
    bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpace(name: CGColorSpace.sRGB)!,
    bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
bitmap.translateBy(x: 0, y: canvasSize.height * scale)
bitmap.scaleBy(x: scale, y: -scale)
NSGraphicsContext.current = NSGraphicsContext(cgContext: bitmap, flipped: true)

NSColor(srgbRed: 0.87, green: 0.89, blue: 0.92, alpha: 1).setFill()
CGRect(origin: .zero, size: canvasSize).fill()

drawInputField(at: CGPoint(x: 36, y: 76))
try drawSingleWindow(skin, at: CGPoint(x: 40, y: 108))

let output = NSBitmapImageRep(cgImage: bitmap.makeImage()!).representation(using: .png, properties: [:])!
try output.write(to: URL(fileURLWithPath: CommandLine.arguments[2]))
