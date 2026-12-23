// 画皮肤素材：候选窗背景和翻页箭头，输出到参数指定的皮肤目录。
import AppKit

struct Theme {
    let panelColor: NSColor
    let borderColor: NSColor
    let panelRadius: CGFloat
    let arrowColor: NSColor
    let arrowHoverColor: NSColor
    let arrowDownColor: NSColor
}

// 颜色取自 Apple 帮助页的候选窗截图：mac-native 对应 macOS 15，mac-classic 对应 10.13。
let themes = [
    "mac-native": Theme(
        panelColor: makeColor(0xFDFDFD), borderColor: makeColor(0xC4C4C4), panelRadius: 6,
        arrowColor: makeColor(0x969696), arrowHoverColor: makeColor(0x4C4C4C), arrowDownColor: makeColor(0x0064E1)),
    "mac-classic": Theme(
        panelColor: makeColor(0xFFFFFF), borderColor: makeColor(0xC8C8C8), panelRadius: 5,
        arrowColor: makeColor(0x969696), arrowHoverColor: makeColor(0x000000), arrowDownColor: makeColor(0x000000)),
]

struct Panel {
    let fileName: String
    let pointSize: CGSize
    let retinaPixelSize: CGSize
    let box: CGRect
}

struct Arrow {
    let fileName: String
    let pointsDown: Bool
    let center: CGPoint
}

// 框的位置都沿用百度默认皮肤。单行图比默认的高 8 点：百度按「图高 + 字号」算窗口高度，
// 与 ini 边距无关，照默认图高做的话选中块会露出窗口。
let panels = [
    Panel(
        fileName: "bg_single", pointSize: CGSize(width: 120, height: 57),
        retinaPixelSize: CGSize(width: 239, height: 113), box: CGRect(x: 8.5, y: 6.5, width: 103, height: 40)),
    Panel(
        fileName: "bg_horizontal", pointSize: CGSize(width: 120, height: 75),
        retinaPixelSize: CGSize(width: 239, height: 149), box: CGRect(x: 8.5, y: 6.5, width: 103, height: 58)),
]

// 参考老版本 macOS 的截图：右侧只有一个向上的灰色小箭头，用作下一页（right）。
// 上一页（left）在第一页不画，翻页后才显示向下箭头，否则鼠标没有地方往回翻。
let arrowSide: CGFloat = 12
let arrowSize = CGSize(width: 8.8, height: 4.6)
let arrows = [
    Arrow(fileName: "left", pointsDown: true, center: CGPoint(x: 6, y: 5.25)),
    Arrow(fileName: "right", pointsDown: false, center: CGPoint(x: 7, y: 5.25)),
]
let disabledArrowAlpha: CGFloat = 0.3

func makeColor(_ hex: Int) -> NSColor {
    NSColor(
        srgbRed: CGFloat(hex >> 16 & 0xFF) / 255, green: CGFloat(hex >> 8 & 0xFF) / 255,
        blue: CGFloat(hex & 0xFF) / 255, alpha: 1)
}

func makeContext(pixelSize: CGSize, scale: CGFloat) -> CGContext {
    let context = CGContext(
        data: nil, width: Int(pixelSize.width), height: Int(pixelSize.height),
        bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpace(name: CGColorSpace.sRGB)!,
        bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!

    // 换成左上角原点，和 ini 的坐标一致。
    context.translateBy(x: 0, y: pixelSize.height)
    context.scaleBy(x: scale, y: -scale)
    return context
}

func writePNG(_ context: CGContext, to url: URL) throws {
    let bitmap = NSBitmapImageRep(cgImage: context.makeImage()!)
    try bitmap.representation(using: .png, properties: [:])!.write(to: url)
}

func drawPanel(_ panel: Panel, theme: Theme, scale: CGFloat) -> CGContext {
    let isRetina = scale > 1
    let context = makeContext(
        pixelSize: isRetina ? panel.retinaPixelSize : panel.pointSize, scale: scale)

    // 1x 下半个点会发虚，向内取整。
    var box = panel.box
    if !isRetina {
        let left = box.minX.rounded(.up)
        let top = box.minY.rounded(.up)
        box = CGRect(x: left, y: top, width: box.maxX.rounded(.down) - left, height: box.maxY.rounded(.down) - top)
    }

    drawBox(box, theme: theme, scale: scale, in: context)
    return context
}

func drawBox(_ box: CGRect, theme: Theme, scale: CGFloat, in context: CGContext) {
    // 阴影参数不受坐标变换影响，要自己乘倍率。
    context.saveGState()
    context.setShadow(
        offset: CGSize(width: 0, height: -2 * scale), blur: 7 * scale,
        color: NSColor.black.withAlphaComponent(0.24).cgColor)
    context.setFillColor(theme.borderColor.cgColor)
    context.addPath(roundedPath(box, radius: theme.panelRadius))
    context.fillPath()
    context.restoreGState()

    let hairline = 1 / scale
    let innerBox = box.insetBy(dx: hairline, dy: hairline)
    context.setFillColor(theme.panelColor.cgColor)
    context.addPath(roundedPath(innerBox, radius: theme.panelRadius - hairline))
    context.fillPath()
}

func roundedPath(_ rect: CGRect, radius: CGFloat) -> CGPath {
    CGPath(roundedRect: rect, cornerWidth: radius, cornerHeight: radius, transform: nil)
}

func drawArrow(_ arrow: Arrow, color: NSColor, scale: CGFloat) -> CGContext {
    let side = arrowSide * scale
    let context = makeContext(pixelSize: CGSize(width: side, height: side), scale: scale)
    let tipOffset = arrow.pointsDown ? arrowSize.height / 2 : -arrowSize.height / 2
    let halfWidth = arrowSize.width / 2

    context.setStrokeColor(color.cgColor)
    context.setLineWidth(1.4)
    context.setLineCap(.round)
    context.setLineJoin(.round)
    context.move(to: CGPoint(x: arrow.center.x - halfWidth, y: arrow.center.y - tipOffset))
    context.addLine(to: CGPoint(x: arrow.center.x, y: arrow.center.y + tipOffset))
    context.addLine(to: CGPoint(x: arrow.center.x + halfWidth, y: arrow.center.y - tipOffset))
    context.strokePath()
    return context
}

guard CommandLine.arguments.count == 3, let theme = themes[CommandLine.arguments[1]] else {
    let themeNames = themes.keys.sorted().joined(separator: "|")
    FileHandle.standardError.write(Data("usage: render-skin <\(themeNames)> <skin-dir>\n".utf8))
    exit(2)
}

let skinDirectory = URL(fileURLWithPath: CommandLine.arguments[2], isDirectory: true)
let arrowColors = [
    (state: "normal", color: theme.arrowColor),
    (state: "hover", color: theme.arrowHoverColor),
    (state: "down", color: theme.arrowDownColor),
    (state: "disable", color: theme.arrowColor.withAlphaComponent(disabledArrowAlpha)),
]

for panel in panels {
    for (scale, suffix) in [(CGFloat(1), ""), (CGFloat(2), "@2x")] {
        let url = skinDirectory.appendingPathComponent("\(panel.fileName)\(suffix).png")
        try writePNG(drawPanel(panel, theme: theme, scale: scale), to: url)
    }
}

for (state, color) in arrowColors {
    for (scale, suffix) in [(CGFloat(1), ""), (CGFloat(2), "@2x"), (CGFloat(3), "@3x")] {
        for arrow in arrows {
            let isHidden = state == "disable" && arrow.fileName == "left"
            let url = skinDirectory.appendingPathComponent("\(arrow.fileName)_\(state)\(suffix).png")
            try writePNG(drawArrow(arrow, color: isHidden ? .clear : color, scale: scale), to: url)
        }
    }
}
