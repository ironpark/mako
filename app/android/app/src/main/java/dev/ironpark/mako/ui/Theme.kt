package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.Card
import androidx.compose.material3.ColorScheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Typography
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.Font
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.LineBreak
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.ironpark.mako.R

// The colours, type and shapes of docs/mobile-v2/prototype/css/tokens.css,
// under Material's names. Ink says "act" and colour says "status": the
// interface has no colour of its own, so a colour on screen is a status or
// a project's look. Depth is a step of tone and, on a light ground, a soft
// shadow (Depth.kt): the page is the ground, surfaceContainerLow a card on
// it, High and Highest what is set into it. What floats (menus, the bar) is
// surfaceContainer, a sheet surfaceContainerLowest.

private val Light: ColorScheme = lightColorScheme(
    primary = Color(0xFF101012), onPrimary = Color(0xFFFFFFFF),
    primaryContainer = Color(0xFFE5E5E8), onPrimaryContainer = Color(0xFF101012),
    secondary = Color(0xFF55555D), onSecondary = Color(0xFFFFFFFF),
    secondaryContainer = Color(0xFFE5E5E8), onSecondaryContainer = Color(0xFF101012),
    tertiary = Color(0xFF55555D), onTertiary = Color(0xFFFFFFFF),
    tertiaryContainer = Color(0xFFE5E5E8), onTertiaryContainer = Color(0xFF101012),
    background = Color(0xFFF7F7F9), onBackground = Color(0xFF101012),
    surface = Color(0xFFF7F7F9), onSurface = Color(0xFF101012),
    surfaceVariant = Color(0xFFE5E5E8), onSurfaceVariant = Color(0xFF55555D),
    surfaceTint = Color(0xFF101012),
    surfaceBright = Color(0xFFFFFFFF), surfaceDim = Color(0xFFE5E5E8),
    surfaceContainerLowest = Color(0xFFFFFFFF), surfaceContainerLow = Color(0xFFFFFFFF),
    surfaceContainer = Color(0xFFFFFFFF), surfaceContainerHigh = Color(0xFFEDEDF0),
    surfaceContainerHighest = Color(0xFFE3E3E8),
    inverseSurface = Color(0xFF232326), inverseOnSurface = Color(0xFFF5F5F6), inversePrimary = Color(0xFFF5F5F6),
    outline = Color(0xFFB4B4BB), outlineVariant = Color(0xFFE6E6E9),
    error = Color(0xFFCD2B31), onError = Color(0xFFFFFFFF),
    errorContainer = Color(0xFFFAE9EA), onErrorContainer = Color(0xFF7A1C1C),
    scrim = Color(0xFF000000),
)

private val Dark: ColorScheme = darkColorScheme(
    primary = Color(0xFFF5F5F6), onPrimary = Color(0xFF0B0B0C),
    primaryContainer = Color(0xFF29292D), onPrimaryContainer = Color(0xFFF5F5F6),
    secondary = Color(0xFFADADB5), onSecondary = Color(0xFF0B0B0C),
    secondaryContainer = Color(0xFF303035), onSecondaryContainer = Color(0xFFF5F5F6),
    tertiary = Color(0xFFADADB5), onTertiary = Color(0xFF0B0B0C),
    tertiaryContainer = Color(0xFF303035), onTertiaryContainer = Color(0xFFF5F5F6),
    background = Color(0xFF0B0B0C), onBackground = Color(0xFFF5F5F6),
    surface = Color(0xFF0B0B0C), onSurface = Color(0xFFF5F5F6),
    surfaceVariant = Color(0xFF29292D), onSurfaceVariant = Color(0xFFADADB5),
    surfaceTint = Color(0xFFF5F5F6),
    surfaceBright = Color(0xFF3A3A40), surfaceDim = Color(0xFF0B0B0C),
    surfaceContainerLowest = Color(0xFF161618), surfaceContainerLow = Color(0xFF151517),
    surfaceContainer = Color(0xFF232326), surfaceContainerHigh = Color(0xFF1F1F23),
    surfaceContainerHighest = Color(0xFF29292D),
    inverseSurface = Color(0xFFF5F5F6), inverseOnSurface = Color(0xFF0B0B0C), inversePrimary = Color(0xFF101012),
    outline = Color(0xFF55555D), outlineVariant = Color(0xFF242427),
    error = Color(0xFFFF6B6E), onError = Color(0xFF2B0B0B),
    errorContainer = Color(0xFF3A1D1E), onErrorContainer = Color(0xFFFFD9D6),
    scrim = Color(0xFF000000),
)

private val BaseTypography = Typography()

/** Lines break between words, in Korean too, where the system can. */
private val WholeWords = LineBreak.Paragraph.copy(wordBreak = LineBreak.WordBreak.Phrase)

/**
 * The type scale: dense to the eye, nothing under 12sp. A screen's own
 * name is headlineMedium, a row's titleSmall, what is under it bodySmall,
 * a conversation bodyLarge.
 */
val MakoTypography: Typography = BaseTypography.copy(
    headlineMedium = BaseTypography.headlineMedium.copy(
        fontSize = 25.sp, lineHeight = 32.sp, fontWeight = FontWeight.Bold, letterSpacing = (-0.75).sp, lineBreak = WholeWords,
    ),
    headlineSmall = BaseTypography.headlineSmall.copy(
        fontSize = 20.sp, lineHeight = 26.sp, fontWeight = FontWeight.Bold, letterSpacing = (-0.5).sp, lineBreak = WholeWords,
    ),
    titleLarge = BaseTypography.titleLarge.copy(
        fontSize = 18.sp, lineHeight = 24.sp, fontWeight = FontWeight.Bold, letterSpacing = (-0.36).sp, lineBreak = WholeWords,
    ),
    titleMedium = BaseTypography.titleMedium.copy(
        fontSize = 15.sp, lineHeight = 20.sp, fontWeight = FontWeight.SemiBold, letterSpacing = (-0.15).sp, lineBreak = WholeWords,
    ),
    titleSmall = BaseTypography.titleSmall.copy(
        fontSize = 14.5.sp, lineHeight = 20.sp, fontWeight = FontWeight.SemiBold, letterSpacing = (-0.1).sp, lineBreak = WholeWords,
    ),
    bodyLarge = BaseTypography.bodyLarge.copy(
        fontSize = 15.sp, lineHeight = 22.sp, fontWeight = FontWeight.Normal, letterSpacing = 0.sp, lineBreak = WholeWords,
    ),
    bodyMedium = BaseTypography.bodyMedium.copy(
        fontSize = 13.5.sp, lineHeight = 19.sp, fontWeight = FontWeight.Normal, letterSpacing = 0.sp, lineBreak = WholeWords,
    ),
    bodySmall = BaseTypography.bodySmall.copy(
        fontSize = 12.5.sp, lineHeight = 17.sp, fontWeight = FontWeight.Normal, letterSpacing = 0.sp, lineBreak = WholeWords,
    ),
    labelLarge = BaseTypography.labelLarge.copy(
        fontSize = 13.sp, lineHeight = 17.sp, fontWeight = FontWeight.SemiBold, letterSpacing = 0.sp, lineBreak = WholeWords,
    ),
    labelMedium = BaseTypography.labelMedium.copy(
        fontSize = 12.5.sp, lineHeight = 17.sp, fontWeight = FontWeight.Medium, letterSpacing = 0.sp, lineBreak = WholeWords,
    ),
    labelSmall = BaseTypography.labelSmall.copy(
        fontSize = 12.sp, lineHeight = 15.sp, fontWeight = FontWeight.Medium, letterSpacing = 0.sp, lineBreak = WholeWords,
    ),
)

/** What code, paths and commands are set in: the terminal's own face. */
val MonoFamily: FontFamily = FontFamily(Font(R.font.d2coding))

/** Enables tabular (monospaced) digits so live counts, percentages, and timers never jitter horizontally. */
fun TextStyle.tabular(): TextStyle = copy(fontFeatureSettings = "tnum")

/** Whether the theme around is the dark one: the phone's, or a part of a screen kept dark, as a terminal's. */
val LocalMakoDark = staticCompositionLocalOf { false }

/**
 * MakoTheme is Material's in the app's own tokens, light or dark as the
 * phone is; dark says otherwise for a part of a screen that is dark in
 * either, as what stands around a terminal.
 */
@Composable
fun MakoTheme(dark: Boolean = isSystemInDarkTheme(), content: @Composable () -> Unit) {
    CompositionLocalProvider(LocalMakoDark provides dark) {
        MaterialTheme(
            colorScheme = if (dark) Dark else Light,
            typography = MakoTypography,
            shapes = MaterialTheme.shapes.copy(
                extraSmall = MakoShapes.Inset, small = MakoShapes.Inset, medium = MakoShapes.Inset,
                large = MakoShapes.Card, extraLarge = RoundedCornerShape(24.dp),
            ),
            content = content,
        )
    }
}

/** The corners of the app's surfaces: containers are soft, controls are round. */
object MakoShapes {
    /** A card, for what is answered or opened as one thing. A list is not one. */
    val Card = RoundedCornerShape(18.dp)

    /** What is set into a card: a command, a result. */
    val Inset = RoundedCornerShape(12.dp)

    /** What is smaller than a row: a picture, a key, a step. */
    val Small = RoundedCornerShape(8.dp)

    /** A word set apart in a line. */
    val Tag = RoundedCornerShape(6.dp)

    /** Where a message is written, one line of it high, or several. */
    val Field = RoundedCornerShape(22.dp)
}

/** The measures a list keeps, so that every row on every screen starts its text on one line. */
object MakoSpace {
    /** From the screen's edge to what is on it. */
    val Gutter: Dp = 16.dp

    /** What leads a row: an agent, a project, a computer. */
    val Lead: Dp = 36.dp

    /** From what leads a row to its text. */
    val RowGap: Dp = 12.dp

    /** Over and under what a row says. */
    val RowPad: Dp = 8.dp

    /** From the screen's edge to what floats over it, or is lifted off it. */
    val Float: Dp = 12.dp

    /** From the edge of a card, or of what is set into one, to what is in it. */
    val Inset: Dp = 12.dp

    /** What a screen leaves under its last row for the bar that floats over it. */
    val UnderBar: Dp = 104.dp
}

/** The colours that are not Material's roles, light or dark as the theme around is. */
object MakoColors {
    /** A ground that stands out from the most raised one: what is off, a track, a way that passes through. */
    val strong: Color @Composable @ReadOnlyComposable get() = if (LocalMakoDark.current) Color(0xFF3A3A40) else Color(0xFFD3D3D9)

    val hairlineWidth: Dp = 1.dp

    /** A line between rows, and round a choice not taken. */
    val hairline: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) Color.White.copy(alpha = 0.08f) else Color.Black.copy(alpha = 0.09f)

    /** What is said last and least: a time, a place, a hint. */
    val faint: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) Color(0xFF8D8D96) else Color(0xFF65656D)

    /** A status's colour as it is read: darker than its dot on a light ground. */
    @Composable @ReadOnlyComposable
    fun statusInk(status: Color): Color = if (LocalMakoDark.current) status else when (status) {
        StatusColors.Working -> Color(0xFF18794E)
        StatusColors.Needs -> Color(0xFFA35200)
        StatusColors.Error -> Color(0xFFCD2B31)
        StatusColors.Unread -> Color(0xFF0B68CB)
        StatusColors.Compacting -> Color(0xFF5B48C2)
        StatusColors.Idle -> Color(0xFF65656D)
        else -> status
    }

    /** A status's colour as it is seen: a dot, a ring, a badge. Amber stays amber, which the ink of it does not. */
    @Composable @ReadOnlyComposable
    fun statusFill(status: Color): Color =
        if (!LocalMakoDark.current && status == StatusColors.Needs) Color(0xFFF59300) else statusInk(status)
}

/**
 * What each status is shown in, one colour to a meaning, the desktop's
 * reading of each. These are the dark theme's; a light one takes them
 * through [MakoColors.statusInk] and [MakoColors.statusFill].
 */
object StatusColors {
    /** A turn runs. */
    val Working = Color(0xFF4CC38A)

    /** It waits for you: an approval, a question, a dialog; or wants a look, as a limit near. */
    val Needs = Color(0xFFFFB224)

    /** It failed, or its provider refused it. */
    val Error = Color(0xFFFF6B6E)

    /** A turn ended that you have not seen. */
    val Unread = Color(0xFF5EB0FF)
    val Compacting = Color(0xFFA698FF)

    /** At rest, asleep, ended. */
    val Idle = Color(0xFF8D8D96)

    /** It went well: a tool's call, a link that is up. */
    val Good = Working
}
