package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.material3.ColorScheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Typography
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp

// The app's colours are the desktop's: neutral greys, a near-black or
// near-white for what acts, and no tint of the wallpaper's, so that the
// colours of the projects' looks and of the sessions' statuses are the
// only colours on screen, and read as what they mean. In the light, what
// is read sits on white cards over a grey ground; in the dark the cards
// are a step lighter than the ground, with a hairline.

private val Light: ColorScheme = lightColorScheme(
    primary = Color(0xFF18181B), onPrimary = Color(0xFFFFFFFF),
    primaryContainer = Color(0xFFE4E4E7), onPrimaryContainer = Color(0xFF18181B),
    secondary = Color(0xFF52525B), onSecondary = Color(0xFFFFFFFF),
    secondaryContainer = Color(0xFFE7E7EA), onSecondaryContainer = Color(0xFF1B1B1D),
    tertiary = Color(0xFF52525B), onTertiary = Color(0xFFFFFFFF),
    tertiaryContainer = Color(0xFFE7E7EA), onTertiaryContainer = Color(0xFF1B1B1D),
    background = Color(0xFFF4F4F5), onBackground = Color(0xFF18181B),
    surface = Color(0xFFF4F4F5), onSurface = Color(0xFF18181B),
    surfaceVariant = Color(0xFFE9E9EC), onSurfaceVariant = Color(0xFF5F5F67),
    surfaceTint = Color(0xFF18181B),
    surfaceBright = Color(0xFFFFFFFF), surfaceDim = Color(0xFFE2E2E5),
    // Cards, sheets and menus are white; what is set into a card is a step greyer.
    surfaceContainerLowest = Color(0xFFFFFFFF), surfaceContainerLow = Color(0xFFFFFFFF),
    surfaceContainer = Color(0xFFFFFFFF), surfaceContainerHigh = Color(0xFFEFEFF1),
    surfaceContainerHighest = Color(0xFFE7E7EA),
    inverseSurface = Color(0xFF27272A), inverseOnSurface = Color(0xFFF4F4F5), inversePrimary = Color(0xFFE4E4E7),
    outline = Color(0xFFB4B4BB), outlineVariant = Color(0xFFE2E2E6),
    error = Color(0xFFC62828), onError = Color(0xFFFFFFFF),
    errorContainer = Color(0xFFFBE3E1), onErrorContainer = Color(0xFF7A1C1C),
    scrim = Color(0xFF000000),
)

private val Dark: ColorScheme = darkColorScheme(
    primary = Color(0xFFEDEDEF), onPrimary = Color(0xFF151517),
    primaryContainer = Color(0xFF2E2E33), onPrimaryContainer = Color(0xFFEDEDEF),
    secondary = Color(0xFFB4B4BC), onSecondary = Color(0xFF151517),
    secondaryContainer = Color(0xFF2B2B30), onSecondaryContainer = Color(0xFFE8E8EB),
    tertiary = Color(0xFFB4B4BC), onTertiary = Color(0xFF151517),
    tertiaryContainer = Color(0xFF2B2B30), onTertiaryContainer = Color(0xFFE8E8EB),
    background = Color(0xFF131315), onBackground = Color(0xFFE6E6E9),
    surface = Color(0xFF131315), onSurface = Color(0xFFE6E6E9),
    surfaceVariant = Color(0xFF2A2A2F), onSurfaceVariant = Color(0xFF9E9EA7),
    surfaceTint = Color(0xFFEDEDEF),
    surfaceBright = Color(0xFF38383D), surfaceDim = Color(0xFF131315),
    surfaceContainerLowest = Color(0xFF0E0E10), surfaceContainerLow = Color(0xFF1A1A1D),
    surfaceContainer = Color(0xFF1E1E21), surfaceContainerHigh = Color(0xFF252529),
    surfaceContainerHighest = Color(0xFF2E2E33),
    inverseSurface = Color(0xFFE6E6E9), inverseOnSurface = Color(0xFF1B1B1D), inversePrimary = Color(0xFF27272A),
    outline = Color(0xFF55555D), outlineVariant = Color(0xFF2F2F35),
    error = Color(0xFFF2726F), onError = Color(0xFF2B0B0B),
    errorContainer = Color(0xFF4A1E1E), onErrorContainer = Color(0xFFFFD9D6),
    scrim = Color(0xFF000000),
)

private val BaseTypography = Typography()

/**
 * Mako's tuned typography: tighter tracking on titles and crisp label
 * hierarchy matching the desktop workspace's quiet precision.
 */
val MakoTypography: Typography = BaseTypography.copy(
    // A screen's own name, where it leads the screen: home's space, the first connection.
    headlineMedium = BaseTypography.headlineMedium.copy(
        fontSize = 28.sp,
        lineHeight = 34.sp,
        fontWeight = FontWeight.Bold,
        letterSpacing = (-0.6).sp,
    ),
    headlineSmall = BaseTypography.headlineSmall.copy(
        fontWeight = FontWeight.SemiBold,
        letterSpacing = (-0.35).sp,
    ),
    titleLarge = BaseTypography.titleLarge.copy(
        fontSize = 20.sp,
        lineHeight = 26.sp,
        fontWeight = FontWeight.Bold,
        letterSpacing = (-0.4).sp,
    ),
    titleMedium = BaseTypography.titleMedium.copy(
        fontSize = 16.sp,
        lineHeight = 22.sp,
        fontWeight = FontWeight.SemiBold,
        letterSpacing = (-0.2).sp,
    ),
    titleSmall = BaseTypography.titleSmall.copy(
        fontSize = 14.sp,
        lineHeight = 20.sp,
        fontWeight = FontWeight.Medium,
        letterSpacing = (-0.1).sp,
    ),
    bodyLarge = BaseTypography.bodyLarge.copy(
        fontSize = 15.5.sp,
        lineHeight = 22.sp,
        letterSpacing = 0.sp,
    ),
    bodyMedium = BaseTypography.bodyMedium.copy(
        fontSize = 14.sp,
        lineHeight = 20.sp,
        letterSpacing = 0.sp,
    ),
    bodySmall = BaseTypography.bodySmall.copy(
        fontSize = 12.5.sp,
        lineHeight = 17.sp,
        letterSpacing = 0.sp,
    ),
    labelLarge = BaseTypography.labelLarge.copy(
        fontSize = 13.sp,
        lineHeight = 18.sp,
        fontWeight = FontWeight.Medium,
        letterSpacing = 0.05.sp,
    ),
    labelMedium = BaseTypography.labelMedium.copy(
        fontSize = 12.sp,
        lineHeight = 16.sp,
        fontWeight = FontWeight.Medium,
        letterSpacing = 0.15.sp,
    ),
    labelSmall = BaseTypography.labelSmall.copy(
        fontSize = 11.sp,
        lineHeight = 14.sp,
        fontWeight = FontWeight.Medium,
        letterSpacing = 0.2.sp,
    ),
)

/** Enables tabular (monospaced) digits so live counts, percentages, and timers never jitter horizontally. */
fun TextStyle.tabular(): TextStyle = copy(fontFeatureSettings = "tnum")

/** Whether the theme around is the dark one: the phone's, or a part of a screen kept dark, as a terminal's. */
val LocalMakoDark = staticCompositionLocalOf { false }

/**
 * MakoTheme is Material's, in the desktop's greys, light or dark as the
 * phone is; dark says otherwise for a part of a screen that is dark in
 * either, as what stands around a terminal.
 */
@Composable
fun MakoTheme(dark: Boolean = isSystemInDarkTheme(), content: @Composable () -> Unit) {
    CompositionLocalProvider(LocalMakoDark provides dark) {
        MaterialTheme(
            colorScheme = if (dark) Dark else Light,
            typography = MakoTypography,
            // Menus and what else Material cuts smallest are rounded as the cards are.
            shapes = MaterialTheme.shapes.copy(extraSmall = RoundedCornerShape(14.dp)),
            content = content,
        )
    }
}

/** The corners of the app's surfaces. */
object MakoShapes {
    /** A card of rows, or one that stands alone. */
    val CardRadius: Dp = 20.dp
    val Card = RoundedCornerShape(CardRadius)

    /** A card that leads its screen: the session to go on with, the computer connected. */
    val Hero = RoundedCornerShape(24.dp)

    /** What is set into a card: a command, a result. */
    val Inset = RoundedCornerShape(12.dp)
}

/**
 * Semantic neutral surface and hairline border helpers that adapt cleanly
 * between light and dark modes while preserving Mako's monochrome palette.
 */
object MakoColors {
    val hairlineWidth: Dp = 1.dp

    /** Subtle 1dp hairline outline for cards, pills, and grouped containers. */
    val cardBorder: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) MaterialTheme.colorScheme.outlineVariant.copy(alpha = 0.72f)
        else Color(0xFF18181B).copy(alpha = 0.08f)

    /** Soft interior divider between rows inside a grouped card. */
    val subtleDivider: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) MaterialTheme.colorScheme.outlineVariant.copy(alpha = 0.55f)
        else Color(0xFF18181B).copy(alpha = 0.07f)

    /** Slightly lifted neutral card surface for banners, sheets, and highlighted blocks. */
    val elevatedCard: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) {
            MaterialTheme.colorScheme.surfaceContainerHigh
        } else {
            MaterialTheme.colorScheme.surfaceContainerLowest
        }

    /** The card that leads a screen: near black in the light, a step up from the cards in the dark. */
    val hero: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) MaterialTheme.colorScheme.surfaceContainerHighest else Color(0xFF18181B)

    /** What is written on [hero]. */
    val onHero: Color = Color(0xFFFFFFFF)

    /** What is written smaller on [hero]. */
    val onHeroMuted: Color = Color(0xFFA1A1AA)

    /** What you said in a conversation: near black in the light, a lifted grey in the dark. */
    val userBubble: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) MaterialTheme.colorScheme.primaryContainer else Color(0xFF18181B)

    /** What is written on [userBubble]. */
    val onUserBubble: Color
        @Composable @ReadOnlyComposable
        get() = if (LocalMakoDark.current) MaterialTheme.colorScheme.onPrimaryContainer else Color(0xFFFFFFFF)

    /** A status's colour where it is read as text on a light ground, darker than its dot. */
    @Composable @ReadOnlyComposable
    fun statusInk(status: Color): Color = if (LocalMakoDark.current) status else when (status) {
        StatusColors.Working, StatusColors.Unread -> Color(0xFF1D4ED8)
        StatusColors.Approval -> Color(0xFFB91C1C)
        StatusColors.Done -> Color(0xFF15803D)
        StatusColors.Waiting -> Color(0xFFB45309)
        StatusColors.Compacting -> Color(0xFF6D28D9)
        StatusColors.Idle, StatusColors.Muted -> Color(0xFF52525B)
        else -> status
    }

    /** Ready-to-use 1dp hairline [BorderStroke] for cards and surfaces. */
    val cardBorderStroke: BorderStroke
        @Composable @ReadOnlyComposable
        get() = BorderStroke(hairlineWidth, cardBorder)
}

/** The colours of a session's status, as the desktop's window shows them. */
object StatusColors {
    val Working = Color(0xFF3B82F6)
    val Waiting = Color(0xFFF59E0B)
    val Done = Color(0xFF22C55E)
    val Idle = Color(0xFF9CA3AF)
    val Approval = Color(0xFFEF4444)
    val Compacting = Color(0xFF8B5CF6)
    val Muted = Color(0xFF71717A)
    val Unread = Color(0xFF3B82F6)
}
