package dev.ironpark.mako.ui

import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.compose.ui.window.DialogWindowProvider
import androidx.core.view.WindowCompat
import dev.ironpark.mako.R
import kotlin.math.min
import kotlinx.coroutines.launch

// The app's shared surfaces: what a screen with nothing to show says, a
// group of rows under a heading, a count, a list still loading, and a sheet.

/**
 * Message is a screen with nothing to list: why, and what to do about it,
 * under an icon that says what kind of nothing it is.
 */
@Composable
fun Message(
    title: String, body: String, action: String? = null, onAction: () -> Unit = {},
    icon: ImageVector? = null, secondary: String? = null, onSecondary: () -> Unit = {},
) {
    Column(
        Modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(32.dp),
        verticalArrangement = Arrangement.Center,
        horizontalAlignment = Alignment.CenterHorizontally,
    ) { EmptyState(title, body, Modifier, action, onAction, icon, secondary, onSecondary) }
}

/** EmptyState is Message's content, for a place that scrolls already. */
@Composable
fun EmptyState(
    title: String, body: String, modifier: Modifier = Modifier, action: String? = null, onAction: () -> Unit = {},
    icon: ImageVector? = null, secondary: String? = null, onSecondary: () -> Unit = {},
) {
    Column(modifier, horizontalAlignment = Alignment.CenterHorizontally) {
        if (icon != null) {
            Surface(
                shape = CircleShape,
                color = MaterialTheme.colorScheme.surfaceContainerLow,
                modifier = Modifier.size(64.dp),
            ) {
                Box(contentAlignment = Alignment.Center) {
                    Icon(icon, null, Modifier.size(28.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                }
            }
            Spacer(Modifier.height(20.dp))
        }
        Text(title, style = MaterialTheme.typography.titleMedium, textAlign = TextAlign.Center)
        if (body.isNotEmpty()) {
            Spacer(Modifier.height(6.dp))
            Text(
                body, style = MaterialTheme.typography.bodyMedium, textAlign = TextAlign.Center,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        if (action != null) {
            Spacer(Modifier.height(24.dp))
            MakoButton(action, onAction)
        }
        if (secondary != null) {
            Spacer(Modifier.height(4.dp))
            MakoButton(secondary, onSecondary, weight = Weight.Plain)
        }
    }
}

/**
 * Section is a group of a screen's rows under its heading. The rows stand on
 * the screen's own ground: a list is type and space, not a card.
 */
@Composable
fun Section(title: String, modifier: Modifier = Modifier, content: @Composable () -> Unit) {
    Column(modifier.fillMaxWidth().padding(vertical = 6.dp)) {
        if (title.isNotEmpty()) SectionLabel(title, Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 8.dp, bottom = 4.dp))
        content()
    }
}

/** SectionLabel is the small heading over a group of rows, as the desktop's sidebar heads its groups. */
@Composable
fun SectionLabel(text: String, modifier: Modifier = Modifier, color: Color = MaterialTheme.colorScheme.onSurfaceVariant) {
    Text(
        text, style = MaterialTheme.typography.labelLarge, color = color, fontWeight = FontWeight.SemiBold,
        modifier = modifier.semantics { heading() },
    )
}

/** CountBadge is a count in a dot of its colour. */
@Composable
internal fun CountBadge(count: Int, color: Color, modifier: Modifier = Modifier) {
    val contentColor = if (color.luminance() > 0.35f) Color(0xFF101012) else Color.White
    Surface(color = color, shape = CircleShape, modifier = modifier.heightIn(min = 18.dp)) {
        Text(
            "$count",
            color = contentColor,
            style = MaterialTheme.typography.labelSmall.tabular(),
            fontWeight = FontWeight.Bold,
            modifier = Modifier.padding(horizontal = 5.5.dp, vertical = 1.dp),
            textAlign = TextAlign.Center,
        )
    }
}

/** Loading is a screen waiting for something, saying what. */
@Composable
internal fun Loading(what: String) {
    Column(Modifier.fillMaxSize(), verticalArrangement = Arrangement.Center, horizontalAlignment = Alignment.CenterHorizontally) {
        CircularProgressIndicator(Modifier.size(28.dp), strokeWidth = 2.5.dp)
        Spacer(Modifier.height(16.dp))
        Text(what, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

/**
 * Placeholder rows is a list's shape while what it lists comes: rows that
 * breathe, without words, so that nothing reads as there being nothing.
 */
@Composable
internal fun PlaceholderRows(count: Int = 4, label: String = "", modifier: Modifier = Modifier) {
    val pulse = rememberInfiniteTransition(label = "placeholder")
    val a by pulse.animateFloat(
        initialValue = 0.42f,
        targetValue = 0.88f,
        animationSpec = infiniteRepeatable(
            tween(1050, easing = MakoMotion.EmphasizedEasing),
            RepeatMode.Reverse,
        ),
        label = "alpha",
    )
    val shade = MaterialTheme.colorScheme.surfaceContainerHigh
    Column(modifier.padding(horizontal = MakoSpace.Gutter, vertical = 12.dp)) {
        if (label.isNotEmpty()) Text(
            label, style = MaterialTheme.typography.labelMedium, color = MakoColors.faint, modifier = Modifier.padding(bottom = 8.dp),
        )
        repeat(count) {
            Row(Modifier.fillMaxWidth().alpha(a).padding(vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Box(Modifier.size(MakoSpace.Lead).clip(CircleShape).background(shade))
                Spacer(Modifier.width(MakoSpace.RowGap))
                Column(Modifier.weight(1f)) {
                    Box(Modifier.fillMaxWidth(0.46f).height(12.dp).clip(RoundedCornerShape(4.dp)).background(shade))
                    Spacer(Modifier.height(8.dp))
                    Box(Modifier.fillMaxWidth(0.76f).height(9.dp).clip(RoundedCornerShape(4.dp)).background(shade))
                }
            }
        }
    }
}

/**
 * CircleIconButton is an action of a screen's header: its icon alone, in a
 * target a finger finds, on a disc of ink once it is selected. marked puts a
 * dot on its corner, as for a computer that cannot be reached.
 */
@Composable
internal fun CircleIconButton(
    icon: ImageVector, description: String, onClick: () -> Unit,
    modifier: Modifier = Modifier, marked: Boolean = false, selected: Boolean = false,
) {
    Box(modifier.size(46.dp), contentAlignment = Alignment.Center) {
        Surface(
            onClick = onClick,
            shape = CircleShape,
            color = if (selected) MaterialTheme.colorScheme.surfaceContainerHigh else Color.Transparent,
            modifier = Modifier.size(40.dp),
        ) {
            Box(contentAlignment = Alignment.Center) { Icon(icon, description, Modifier.size(20.dp)) }
        }
        if (marked) Box(
            Modifier.align(Alignment.TopEnd).padding(top = 4.dp, end = 4.dp).size(10.dp)
                .background(MaterialTheme.colorScheme.surface, CircleShape).padding(2.dp)
                .background(MakoColors.statusFill(StatusColors.Needs), CircleShape),
        )
    }
}

/** StatusChip is a status as a word in its colour, after its dot, which breathes while it is live. */
@Composable
internal fun StatusChip(text: String, color: Color, modifier: Modifier = Modifier, live: Boolean = false) {
    Row(modifier.heightIn(min = 20.dp), verticalAlignment = Alignment.CenterVertically) {
        PulsingStatusDot(MakoColors.statusFill(color), active = live, size = 6.dp)
        Spacer(Modifier.width(6.dp))
        Text(text, style = MaterialTheme.typography.labelSmall, fontWeight = FontWeight.SemiBold, color = MakoColors.statusInk(color), maxLines = 1)
    }
}

/**
 * Sheet is what opens over a screen without leaving it: its title, and its
 * content, which scrolls. A step of tone further from its ground than the
 * screen's, so that what is set into it still reads as set in.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun Sheet(onDismiss: () -> Unit, title: String = "", note: String = "", content: @Composable ColumnScope.() -> Unit) {
    val colors = MaterialTheme.colorScheme
    val state = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    val scope = rememberCoroutineScope()
    val close: () -> Unit = { scope.launch { state.hide() }.invokeOnCompletion { if (!state.isVisible) onDismiss() } }
    ModalBottomSheet(
        onDismissRequest = onDismiss, sheetState = state,
        containerColor = colors.surfaceContainerLowest, shape = RoundedCornerShape(topStart = 24.dp, topEnd = 24.dp),
        dragHandle = {
            Box(Modifier.height(18.dp), contentAlignment = Alignment.Center) {
                Box(Modifier.size(32.dp, 4.dp).background(MakoColors.strong, CircleShape))
            }
        },
    ) {
        OnRaised(raisedColors().copy(surface = colors.surfaceContainerLowest)) {
            Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(bottom = 16.dp)) {
                if (title.isNotEmpty()) Row(Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 2.dp, bottom = 8.dp)) {
                    Column(Modifier.weight(1f)) {
                        Text(title, style = MaterialTheme.typography.titleLarge, modifier = Modifier.semantics { heading() })
                        if (note.isNotEmpty()) Text(note, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    }
                    Spacer(Modifier.width(12.dp))
                    CloseButton(close)
                }
                content()
            }
        }
    }
}

/** CloseButton closes what stands over a screen, from its corner. */
@Composable
internal fun CloseButton(onClick: () -> Unit, modifier: Modifier = Modifier) {
    Box(
        modifier.size(32.dp).clip(CircleShape).background(MaterialTheme.colorScheme.surfaceContainerHigh).clickable(role = Role.Button, onClick = onClick),
        contentAlignment = Alignment.Center,
    ) { Icon(MakoIcons.Close, stringResource(R.string.close), Modifier.size(16.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant) }
}

/** FullDialog is a page over the screen, from edge to edge; the system's bars over it read as the theme has them. */
@Composable
internal fun FullDialog(onDismiss: () -> Unit, content: @Composable () -> Unit) =
    Dialog(onDismiss, DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false)) {
        val view = LocalView.current
        val dark = LocalMakoDark.current
        SideEffect {
            val window = (view.parent as? DialogWindowProvider)?.window ?: return@SideEffect
            WindowCompat.getInsetsController(window, view).run {
                isAppearanceLightStatusBars = !dark
                isAppearanceLightNavigationBars = !dark
            }
        }
        content()
    }
