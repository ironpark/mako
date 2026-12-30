package dev.ironpark.mako.ui

import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Dashboard
import androidx.compose.material.icons.outlined.Folder
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.workspace.LOOK_COLORS
import dev.ironpark.mako.workspace.Look
import dev.ironpark.mako.workspace.WorkspaceView
import dev.ironpark.mako.workspace.view
import kotlin.math.min

/** How often the projects' tab asks the computer for its panels' titles: they change seldom, and the tab is on screen long. */
private const val PANEL_TITLES_POLL = 20_000L

/**
 * ProjectsTab is every project of the space shown, the pinned first, and
 * over them what the computer's plugins and agents show beside them all.
 */
@Composable
internal fun ProjectsTab(mesh: Mesh, o: Overview, state: RootState, actions: RootActions, panelsNode: String?) {
    val act = actor()
    val workspace by mesh.workspace.collectAsState()
    val view = o.view
    val spaceAt = if (view.held) view.spaceIndex(state.space.value) else 0
    val shown = remember(o.projects, spaceAt, view.pinnedProjects) { homeProjects(o.projects, spaceAt, view.pinnedProjects) }
    val (pinned, rest) = shown.partition { it.pinned }
    val panels = rememberPanelSources(mesh, panelsNode, view.spaceId(spaceAt), poll = PANEL_TITLES_POLL)
    val titles = panels.listed?.let { panels.panels.filter { it.kind != KIND_MISSING }.map { it.title } }
    val canStart = o.nodes.any { it.trustsUs }

    LazyColumn(Modifier.fillMaxSize(), state.projects, contentPadding = PaddingValues(bottom = MakoSpace.UnderBar)) {
        if (view.spaces.isNotEmpty()) item(key = "spaces") { SpaceChips(view, spaceAt) { state.space.value = view.spaceId(it) } }
        // A computer that lists its panels and has none offers none; an older one is offered, as it cannot say.
        if (panelsNode != null && mesh.showsBlocks(panelsNode) && (titles == null || panels.panels.isNotEmpty())) item(key = "panels") {
            ActionRow(
                Icons.Outlined.Dashboard, stringResource(R.string.panels),
                titles?.takeIf { it.isNotEmpty() }?.joinToString(" · ") ?: stringResource(R.string.panels_note), opens = true,
            ) { actions.panels(panelsNode) }
        }
        fun group(name: String, projects: List<ProjectItem>, heading: Int) {
            if (projects.isEmpty()) return
            item(key = name) { ListHeading(stringResource(heading), projects.size, Modifier.animateItem()) }
            items(projects, key = { "$name:${it.key}" }) { p ->
                val scope = p.scope
                ProjectRow(
                    mesh, p, o.manyNodes, onClick = { actions.project(p) }, Modifier.animateItem(),
                    onPin = if (scope != null && workspace.editable) ({
                        act { if (p.pinned) p.pins.forEach { mesh.pinScope(it, false) } else mesh.pinScope(scope, true) }
                    }) else null,
                    onNew = if (canStart) ({ actions.new(p, "") }) else null,
                )
            }
        }
        group("pinned", pinned, R.string.pinned)
        group("all", rest, if (pinned.isEmpty()) R.string.projects else R.string.other_projects)
        if (shown.isEmpty()) item(key = "none") {
            EmptyState(
                stringResource(R.string.no_projects), stringResource(R.string.no_projects_body), Modifier.fillMaxWidth().padding(32.dp),
                action = if (canStart) stringResource(R.string.new_session) else null, onAction = { actions.new(null, "") }, icon = Icons.Outlined.Folder,
            )
        }
    }
}

/** The desktop's spaces, the one shown lit; every project's first, unless the workspace leaves it out. */
@Composable
private fun SpaceChips(view: WorkspaceView, current: Int, onChoose: (Int) -> Unit) {
    Row(
        Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = MakoSpace.Gutter).selectableGroup(),
        horizontalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        for (i in view.firstSpace()..view.spaces.size) {
            val sp = view.spaces.getOrNull(i - 1)
            val color = sp?.color?.takeIf { c -> LOOK_COLORS.any { it.first == c } }?.let { Look("", it).tint() }
            ChoiceChip(
                when {
                    sp == null -> stringResource(R.string.all_spaces)
                    sp.name.isNotEmpty() -> sp.name
                    else -> stringResource(R.string.space_n, i)
                },
                chosen = i == current, color = color,
            ) { onChoose(i) }
        }
    }
}

/** ChoiceChip is one choice among several in a line, the one taken in ink. */
@Composable
internal fun ChoiceChip(text: String, chosen: Boolean, color: Color? = null, onClick: () -> Unit) {
    val colors = MaterialTheme.colorScheme
    Surface(
        selected = chosen, onClick = onClick, shape = CircleShape,
        color = if (chosen) colors.primary else colors.surfaceContainerHigh, contentColor = if (chosen) colors.onPrimary else colors.onSurface,
    ) {
        Row(Modifier.heightIn(min = 32.dp).padding(horizontal = 12.dp), verticalAlignment = Alignment.CenterVertically) {
            if (color != null) {
                Dot(color, size = 7.dp)
                Spacer(Modifier.width(6.dp))
            }
            Text(text, style = MaterialTheme.typography.labelMedium, maxLines = 1)
        }
    }
}
