package dev.ironpark.mako.ui

import androidx.compose.runtime.getValue
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.PathParser
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.v2.Attach
import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.Usage
import dev.ironpark.mako.v2.Worktree
import dev.ironpark.mako.workspace.Folder
import java.io.File

/**
 * The app's own icons: outlines on a 24-unit square, of one stroke with
 * round joins. They are docs/mobile-v2/prototype/js/icons.js's.
 */
internal object MakoIcons {
    val Now by outline("M4 13.5 9.5 4l1.8 7H20l-5.5 9.5-1.8-7Z")
    val Projects by outline("M5.5 3.5h3a2 2 0 0 1 2 2v3a2 2 0 0 1 -2 2h-3a2 2 0 0 1 -2 -2v-3a2 2 0 0 1 2 -2Z M15.5 3.5h3a2 2 0 0 1 2 2v3a2 2 0 0 1 -2 2h-3a2 2 0 0 1 -2 -2v-3a2 2 0 0 1 2 -2Z M5.5 13.5h3a2 2 0 0 1 2 2v3a2 2 0 0 1 -2 2h-3a2 2 0 0 1 -2 -2v-3a2 2 0 0 1 2 -2Z M15.5 13.5h3a2 2 0 0 1 2 2v3a2 2 0 0 1 -2 2h-3a2 2 0 0 1 -2 -2v-3a2 2 0 0 1 2 -2Z")
    val Computer by outline("M5.2 4.5h13.6a2.2 2.2 0 0 1 2.2 2.2v7.1a2.2 2.2 0 0 1 -2.2 2.2h-13.6a2.2 2.2 0 0 1 -2.2 -2.2v-7.1a2.2 2.2 0 0 1 2.2 -2.2Z M8.5 20h7M12 16v4")
    val Settings by outline("M3.500 8h8.300M17.200 8h3.300M3.500 16h3.300M12.200 16h8.300 M11.8 8a2.7 2.7 0 1 0 5.4 0a2.7 2.7 0 1 0 -5.4 0Z M6.8 16a2.7 2.7 0 1 0 5.4 0a2.7 2.7 0 1 0 -5.4 0Z")
    val Via by outline("M2.3 12a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M17.3 12a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M6.700 12h10.600 M12 8.500v7")
    val Plus by outline("M12 5v14M5 12h14")
    val Back by outline("m14.5 5.5-6.5 6.5 6.5 6.5")
    val Chevron by outline("m9.5 5.5 6.5 6.5-6.5 6.5")
    val Down by outline("m5.5 9.5 6.5 6.5 6.5-6.5")
    val Up by outline("m5.5 14.5 6.5-6.5 6.5 6.5")
    val Close by outline("M6 6l12 12M18 6 6 18")
    val More by solid("M3.8 12a1.7 1.7 0 1 0 3.4 0a1.7 1.7 0 1 0 -3.4 0Z M10.3 12a1.7 1.7 0 1 0 3.4 0a1.7 1.7 0 1 0 -3.4 0Z M16.8 12a1.7 1.7 0 1 0 3.4 0a1.7 1.7 0 1 0 -3.4 0Z")
    val Search by outline("M4.5 11a6.5 6.5 0 1 0 13 0a6.5 6.5 0 1 0 -13 0Z M16 16l4.5 4.5")
    val Check by outline("m5 12.5 4.5 4.5L19 7.5")
    val Checks by outline("m2.5 12.5 4 4 8-9M11.5 15l1.5 1.5 8.5-9")
    val Send by outline("M12 19V5.500M6 11l6-6 6 6")
    val Stop by solid("M9.5 7h5a2.5 2.5 0 0 1 2.5 2.5v5a2.5 2.5 0 0 1 -2.5 2.5h-5a2.5 2.5 0 0 1 -2.5 -2.5v-5a2.5 2.5 0 0 1 2.5 -2.5Z")
    val Mic by outline("M12 3.5h0a3 3 0 0 1 3 3v5a3 3 0 0 1 -3 3h-0a3 3 0 0 1 -3 -3v-5a3 3 0 0 1 3 -3Z M5.5 11.5a6.5 6.5 0 0 0 13 0M12 18v3")
    val Attach by outline("m20 11.5-7.8 7.8a5 5 0 0 1-7.1-7.1l8-8a3.4 3.4 0 0 1 4.8 4.8l-7.9 7.9a1.7 1.7 0 0 1-2.4-2.4l7.2-7.2")
    val At by outline("M8.5 12a3.5 3.5 0 1 0 7 0a3.5 3.5 0 1 0 -7 0Z M15.5 8.5v4.700a2.4 2.4 0 0 0 4.8 0V12a8.3 8.3 0 1 0-3.3 6.6")
    val Sparkle by outline("M12 3.5 13.8 9l5.7 1.8-5.7 1.8L12 18l-1.8-5.4-5.7-1.8L10.2 9Z M19 16.5v4M17 18.5h4")
    val Pin by outline("M9 4h6l-1 6 3.5 3.5h-11L10 10Z M12 13.5V20")
    val Edit by outline("M4 20h4L19.5 8.5a2.1 2.1 0 0 0-3-3L5 17ZM14.5 7.5l3 3")
    val Trash by outline("M4.5 7h15M9.5 7V4.500h5V7M6.5 7l.8 12.5h9.400L17.5 7")
    val Moon by outline("M19.5 14.5A8 8 0 0 1 9.5 4.5a8 8 0 1 0 10 10Z")
    val Bell by outline("M6 16.5V11a6 6 0 0 1 12 0v5.500l1.5 2h-15Z M10 20.5a2.2 2.2 0 0 0 4 0")
    val Copy by outline("M11 8.5h6a2.5 2.5 0 0 1 2.5 2.5v6a2.5 2.5 0 0 1 -2.5 2.5h-6a2.5 2.5 0 0 1 -2.5 -2.5v-6a2.5 2.5 0 0 1 2.5 -2.5Z M15.5 5.5v-1a1 1 0 0 0-1-1h-9a1 1 0 0 0-1 1v9a1 1 0 0 0 1 1h1")
    val Undo by outline("M8.5 5 4.5 9l4 4 M4.5 9h9a6 6 0 0 1 0 12h-3")
    val Refresh by outline("M4.5 12a7.5 7.5 0 0 1 13-5l2 2M19.5 4.5V9H15 M19.5 12a7.5 7.5 0 0 1-13 5l-2-2M4.5 19.5V15H9")
    val Qr by outline("M4.7 3.5h4.1a1.2 1.2 0 0 1 1.2 1.2v4.1a1.2 1.2 0 0 1 -1.2 1.2h-4.1a1.2 1.2 0 0 1 -1.2 -1.2v-4.1a1.2 1.2 0 0 1 1.2 -1.2Z M15.2 3.5h4.1a1.2 1.2 0 0 1 1.2 1.2v4.1a1.2 1.2 0 0 1 -1.2 1.2h-4.1a1.2 1.2 0 0 1 -1.2 -1.2v-4.1a1.2 1.2 0 0 1 1.2 -1.2Z M4.7 14h4.1a1.2 1.2 0 0 1 1.2 1.2v4.1a1.2 1.2 0 0 1 -1.2 1.2h-4.1a1.2 1.2 0 0 1 -1.2 -1.2v-4.1a1.2 1.2 0 0 1 1.2 -1.2Z M14 14h2.500v2.500H14zM18 18h2.500v2.500H18zM18 14h2.500M14 18.5V20.5")
    val Link by outline("M10 14a4 4 0 0 0 5.7 0l3-3A4 4 0 0 0 13 5.3l-1 1 M14 10a4 4 0 0 0-5.7 0l-3 3A4 4 0 0 0 11 18.7l1-1")
    val Chat by outline("M4.5 6.5a2.5 2.5 0 0 1 2.5-2.5h10a2.5 2.5 0 0 1 2.5 2.5v7a2.5 2.5 0 0 1-2.5 2.5h-5l-4.5 3.5V16H7a2.5 2.5 0 0 1-2.5-2.5Z")
    val Terminal by outline("M5.8 4.5h12.4a2.8 2.8 0 0 1 2.8 2.8v9.4a2.8 2.8 0 0 1 -2.8 2.8h-12.4a2.8 2.8 0 0 1 -2.8 -2.8v-9.4a2.8 2.8 0 0 1 2.8 -2.8ZM7.5 9.5l3 2.5-3 2.5M13 14.5h3.5")
    val Diff by outline("M12 3.5v7M8.5 7h7M8.5 17.5h7 M5 13h14")
    val File by outline("M6.5 3.5h7l4.5 4.5V19a1.5 1.5 0 0 1-1.5 1.5h-10A1.5 1.5 0 0 1 5 19V5a1.5 1.5 0 0 1 1.5-1.5Z M13.5 3.5V8H18")
    val Folder by outline("M3.5 7a2 2 0 0 1 2-2h4l2 2.5h7a2 2 0 0 1 2 2V17a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2Z")
    val Branch by outline("M4.8 5.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M4.8 18.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M14.8 8a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M7 7.7v8.600M17 10.2c0 3.3-4 3-7.5 4.5")
    val Worktree by outline("M12 21v-7M12 14 7 9.5M12 14l5-4.5 M9.8 5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M4.2 8.5a1.8 1.8 0 1 0 3.6 0a1.8 1.8 0 1 0 -3.6 0Z M16.2 8.5a1.8 1.8 0 1 0 3.6 0a1.8 1.8 0 1 0 -3.6 0Z")
    val Agents by outline("M9.5 6a2.5 2.5 0 1 0 5 0a2.5 2.5 0 1 0 -5 0Z M3 17.5a2.5 2.5 0 1 0 5 0a2.5 2.5 0 1 0 -5 0Z M16 17.5a2.5 2.5 0 1 0 5 0a2.5 2.5 0 1 0 -5 0Z M12 8.5v3.500M12 12l-5 3.5M12 12l5 3.5")
    val Cpu by outline("M8.5 6.5h7a2 2 0 0 1 2 2v7a2 2 0 0 1 -2 2h-7a2 2 0 0 1 -2 -2v-7a2 2 0 0 1 2 -2Z M10 3.5v3M14 3.5v3M10 17.5v3M14 17.5v3M3.5 10h3M3.5 14h3M17.5 10h3M17.5 14h3")
    val Port by outline("M3.5 12a8.5 8.5 0 1 0 17 0a8.5 8.5 0 1 0 -17 0Z M3.5 12h17M12 3.5c2.5 2.5 3.5 5.3 3.5 8.5s-1 6-3.5 8.5c-2.5-2.5-3.5-5.3-3.5-8.5S9.5 6 12 3.5Z")
    val Shield by outline("M12 3.5 19 6v6c0 4.2-2.8 7.3-7 8.5-4.2-1.2-7-4.3-7-8.5V6Z")
    val ShieldCheck by outline("M12 3.5 19 6v6c0 4.2-2.8 7.3-7 8.5-4.2-1.2-7-4.3-7-8.5V6ZM8.8 12l2.3 2.3 4.2-4.6")
    val Key by outline("M4 15.5a4 4 0 1 0 8 0a4 4 0 1 0 -8 0ZM11 12.5l8.5-8.5M16 7.5l2.5 2.5")
    val Target by outline("M3.5 12a8.5 8.5 0 1 0 17 0a8.5 8.5 0 1 0 -17 0Z M7.5 12a4.5 4.5 0 1 0 9 0a4.5 4.5 0 1 0 -9 0Z M11.2 12a0.8 0.8 0 1 0 1.6 0a0.8 0.8 0 1 0 -1.6 0Z")
    val Rewind by outline("M4 12a8 8 0 1 0 2.6-5.9L4 8.5 M4 4v4.500h4.500M12 8v4.500l3 1.8")
    val Fork by outline("M4.3 5.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M15.3 5.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M9.8 18.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M6.5 7.7c0 4 5.5 3.3 5.5 8.6M17.5 7.7c0 4-5.5 3.3-5.5 8.6")
    val Swap by outline("M4 8.5h14.500L15 5M20 15.5H5.500L9 19")
    val Sleep by outline("M8.5 4.5h5.500l-5.5 6.5h5.500M15.5 13h4.500l-4.5 5.5h4.5")
    val Side by outline("M4.5 5.5h9a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2H9l-3 2.5V13.500H4.5 M18 10.5h1.500v6H18v2l-2.5-2H12")
    val Routine by outline("M4.5 12.5a7.5 7.5 0 1 0 15 0a7.5 7.5 0 1 0 -15 0Z M12 8.5v4l2.8 1.7M9 2.5h6")
    val Panel by outline("M6.3 4h11.4a2.8 2.8 0 0 1 2.8 2.8v10.4a2.8 2.8 0 0 1 -2.8 2.8h-11.4a2.8 2.8 0 0 1 -2.8 -2.8v-10.4a2.8 2.8 0 0 1 2.8 -2.8Z M3.5 9.5h17M9.5 9.5V20")
    val Usage by outline("M4 19.5h16M7 16v-4.5M12 16V6M17 16V9.5")
    val Globe by outline("M3.5 12a8.5 8.5 0 1 0 17 0a8.5 8.5 0 1 0 -17 0Z M3.5 12h17M12 3.5a12.5 12.5 0 0 1 0 17a12.5 12.5 0 0 1 0 -17Z")
    val Phone by outline("M9.6 2.5h4.8a2.6 2.6 0 0 1 2.6 2.6v13.8a2.6 2.6 0 0 1 -2.6 2.6h-4.8a2.6 2.6 0 0 1 -2.6 -2.6v-13.8a2.6 2.6 0 0 1 2.6 -2.6Z M10.5 18.5h3")
    val Server by outline("M5.5 4h13a2 2 0 0 1 2 2v2.5a2 2 0 0 1 -2 2h-13a2 2 0 0 1 -2 -2v-2.5a2 2 0 0 1 2 -2Z M5.5 13.5h13a2 2 0 0 1 2 2v2.5a2 2 0 0 1 -2 2h-13a2 2 0 0 1 -2 -2v-2.5a2 2 0 0 1 2 -2Z M7 7.3h.01M7 16.8h.01M11 7.3h6M11 16.8h6")
    val Laptop by outline("M6.5 5h11a2 2 0 0 1 2 2v6.5a2 2 0 0 1 -2 2h-11a2 2 0 0 1 -2 -2v-6.5a2 2 0 0 1 2 -2Z M2.5 19h19")
    val Cloud by outline("M7 18.5a4.5 4.5 0 0 1-.6-8.96 6 6 0 0 1 11.5 1.5A3.8 3.8 0 0 1 17.5 18.5Z")
    val Bolt by outline("M13 3 5.5 13.5H11L10 21l8-11h-5.5Z")
    val Clock by outline("M3.5 12a8.5 8.5 0 1 0 17 0a8.5 8.5 0 1 0 -17 0Z M12 7.5V12l3 2")
    val Warn by outline("M12 4 21 19.5H3Z M12 10v4.500M12 17.2v.1")
    val Question by outline("M3.5 12a8.5 8.5 0 1 0 17 0a8.5 8.5 0 1 0 -17 0Z M9.5 9.5a2.6 2.6 0 1 1 3.6 2.4c-.7.4-1.1.9-1.1 1.8M12 16.8v.1")
    val Plan by outline("M8 6h11M8 12h11M8 18h7 M3.5 6l.9.9L6 5.2M3.5 12l.9.9L6 11.2 M3.8 18a0.9 0.9 0 1 0 1.8 0a0.9 0.9 0 1 0 -1.8 0Z")
    val Merge by outline("M4.3 5.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M4.3 18.5a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M15.3 12a2.2 2.2 0 1 0 4.4 0a2.2 2.2 0 1 0 -4.4 0Z M6.5 7.7v8.600M6.5 7.7c0 3 3.5 4.3 8.8 4.3")
    val Expand by outline("M9 4.5H4.500V9M15 4.5h4.500V9M9 19.5H4.500V15M15 19.5h4.500V15")
    val Eye by outline("M2.5 12S6 5.5 12 5.5 21.5 12 21.5 12 18 18.5 12 18.5 2.5 12 2.5 12Z M9.2 12a2.8 2.8 0 1 0 5.6 0a2.8 2.8 0 1 0 -5.6 0Z")
    val Lock by outline("M7.5 10.5h9a2.5 2.5 0 0 1 2.5 2.5v5a2.5 2.5 0 0 1 -2.5 2.5h-9a2.5 2.5 0 0 1 -2.5 -2.5v-5a2.5 2.5 0 0 1 2.5 -2.5Z M8 10.5V8a4 4 0 0 1 8 0v2.5")
    val Info by outline("M3.5 12a8.5 8.5 0 1 0 17 0a8.5 8.5 0 1 0 -17 0Z M12 11v5.500M12 7.7v.1")
    val Download by outline("M12 4v11M7 10.5l5 5 5-5M4.5 19.5h15")
    val Layers by outline("m12 3.5 8.5 4.5-8.5 4.5L3.5 8ZM3.5 12.5l8.5 4.5 8.5-4.5M3.5 16.5 12 21l8.5-4.5")
    val Play by solid("M8 5.5v13l11-6.5Z")
    val Comment by outline("M4.5 6.5a2.5 2.5 0 0 1 2.5-2.5h10a2.5 2.5 0 0 1 2.5 2.5v7a2.5 2.5 0 0 1-2.5 2.5h-5l-4.5 3.5V16H7a2.5 2.5 0 0 1-2.5-2.5Z M8.5 8.5h7M8.5 11.5h4.5")

    /** The app's mark, in its own colours: the one place they are used. */
    val Mark: ImageVector by lazy {
        val brush = Brush.linearGradient(
            0f to Color(0xFF64E7C6), 0.52f to Color(0xFF6BA9F8), 1f to Color(0xFFB095FF), start = Offset(33.39f, 69.91f), end = Offset(73.67f, 33.84f),
        )
        ImageVector.Builder("Mark", 24.dp, 22.dp, 52f, 48f).apply {
            addGroup(translationX = -28f, translationY = -30f)
            addPath(nodes("M41.14,34.08 L58.04,42.86 Q59.3,43.58 60.62,42.86 L76.01,34.33 C77.51,33.42 78.17,33.84 77.87,35.41 C77.33,40.82 74.63,45.93 72.76,51.16 C71.5,55 72.28,58.55 72.58,62.64 C72.88,65.22 72.1,66.73 70.96,66.37 C70.18,66.24 69.94,65.52 69.34,64.5 C66.51,59.39 63.39,56.63 59.6,54.58 C55.57,52.42 50.04,50.8 46.68,48.33 C43.19,45.45 40.66,40.82 39.82,35.89 C39.4,34.27 39.82,33.48 41.14,34.08 Z"), fill = brush)
            addPath(nodes("M36.82,43.16 C39.46,47.43 40.6,49.83 43.25,52.06 C46.07,54.4 50.16,56.15 54.67,58.13 C58.34,59.81 60.08,61.14 62,63.9 C64.41,67.15 65.97,70.87 66.75,72.5 C67.35,74 66.45,74.3 65.13,73.58 L49.5,65.82 Q48.18,65.22 47.1,65.82 L32.85,74.12 C31.35,75.02 30.57,74.66 30.81,72.98 C31.41,69.49 33.15,64.56 34.23,59.15 C35.07,55.79 34.89,53.68 34.71,50.5 L34.29,45.03 C34.11,43.46 34.65,42.32 35.55,42.26 C36.16,42.26 36.46,42.62 36.82,43.16 Z"), fill = brush)
            clearGroup()
        }.build()
    }

    private fun nodes(path: String) = PathParser().parsePathString(path).toNodes()

    private fun outline(path: String) = lazy {
        ImageVector.Builder("Mako", 24.dp, 24.dp, 24f, 24f).addPath(
            nodes(path), stroke = SolidColor(Color.Black), strokeLineWidth = 1.8f, strokeLineCap = StrokeCap.Round, strokeLineJoin = StrokeJoin.Round,
        ).build()
    }

    private fun solid(path: String) = lazy {
        ImageVector.Builder("Mako", 24.dp, 24.dp, 24f, 24f).addPath(nodes(path), fill = SolidColor(Color.Black)).build()
    }
}
