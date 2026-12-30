package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.workspace.view
import kotlin.math.min

/** How often the projects' tab asks the computer for its panels' titles: they change seldom, and the tab is on screen long. */
private const val PANEL_TITLES_POLL = 20_000L

/**
 * ProjectsTab is every project of the space shown, the pinned first and as
 * cards, and under them what the computer's plugins and agents show beside
 * them all.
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

    fun pin(p: ProjectItem): (() -> Unit)? {
        val scope = p.scope
        if (scope == null || !workspace.editable) return null
        return { act { if (p.pinned) p.pins.forEach { mesh.pinScope(it, false) } else mesh.pinScope(scope, true) } }
    }
    fun new(p: ProjectItem): (() -> Unit)? = if (canStart) ({ actions.new(p, "") }) else null

    LazyColumn(Modifier.fillMaxSize(), state.projects, contentPadding = PaddingValues(bottom = MakoSpace.UnderBar)) {
        item(key = "title") { TabTitle(stringResource(R.string.projects)) }
        if (pinned.isNotEmpty()) {
            item(key = "pinned") { ListHeading(stringResource(R.string.pinned), Modifier.animateItem()) }
            items(pinned.chunked(2), key = { row -> "pinned:" + row.joinToString("\u0000") { it.key } }) { row ->
                Row(Modifier.animateItem().padding(horizontal = MakoSpace.Gutter, vertical = 4.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    for (p in row) ProjectCard(mesh, p, onClick = { actions.project(p) }, Modifier.weight(1f), onPin = pin(p), onNew = new(p))
                    if (row.size == 1) Spacer(Modifier.weight(1f))
                }
            }
        }
        if (rest.isNotEmpty()) {
            item(key = "all") { ListHeading(stringResource(if (pinned.isEmpty()) R.string.all_projects else R.string.other_projects), Modifier.animateItem()) }
            itemsIndexed(rest, key = { _, p -> "all:${p.key}" }) { i, p ->
                ProjectRow(mesh, p, onClick = { actions.project(p) }, Modifier.animateItem().lineAbove(i > 0), onPin = pin(p), onNew = new(p))
            }
        }
        if (shown.isEmpty()) item(key = "none") {
            EmptyState(
                stringResource(R.string.no_projects), stringResource(R.string.no_projects_body), Modifier.fillMaxWidth().padding(32.dp),
                action = if (canStart) stringResource(R.string.new_session) else null, onAction = { actions.new(null, "") }, icon = MakoIcons.Projects,
            )
        }
        // A computer that lists its panels and has none offers none; an older one is offered, as it cannot say.
        if (panelsNode != null && mesh.showsBlocks(panelsNode) && (titles == null || panels.panels.isNotEmpty())) item(key = "panels") {
            Column(Modifier.animateItem()) {
                ListHeading(stringResource(R.string.panels), action = mesh.nodeName(panelsNode), opens = true) { actions.panels(panelsNode) }
                Row(
                    Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = MakoSpace.Gutter, vertical = 2.dp),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    for (title in titles?.distinct() ?: listOf(stringResource(R.string.panels_note))) Row(
                        Modifier.clip(MakoShapes.Inset).background(MaterialTheme.colorScheme.surfaceContainerLow).clickable(role = Role.Button) { actions.panels(panelsNode) }
                            .heightIn(min = 44.dp).padding(start = 11.dp, end = 14.dp),
                        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp),
                    ) {
                        Icon(MakoIcons.Panel, null, Modifier.size(19.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                        Text(title, style = MaterialTheme.typography.titleSmall, maxLines = 1)
                    }
                }
            }
        }
    }
}
