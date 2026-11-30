package dev.ironpark.mako.blocks

import dev.ironpark.mako.net.MakoException
import dev.ironpark.mako.v2.BlockUpdate
import dev.ironpark.mako.v2.UiNode
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.IOException

class BlockFeedTest {
    private fun input(value: String) = UiNode.newBuilder().setId("q").setKind("input").setValue(value).setChange(true).build()
    private fun tree(value: String) = UiNode.newBuilder().setId("").setKind("column").addChildren(input(value)).build()

    /** A field entered and left untouched sends no change, nor one whose value the block's answer set. */
    @Test
    fun leavingAnInputSendsOnlyWhatTheUserChanged() {
        val form = BlockForm()
        form.sync(tree("a"))
        assertNull(form.leave(input("a")))
        form.set("q", "b")
        assertEquals("b", form.leave(input("a")))
        assertNull(form.leave(input("a")))
        // The block answers the change with a value of its own.
        form.sync(tree("c"))
        assertEquals("c", form.value(input("c")))
        assertNull(form.leave(input("c")))
        form.set("q", "d")
        assertEquals("d", form.submit(input("c")))
        assertNull(form.leave(input("c")))
    }

    @Test
    fun textareaAndTabsValuesAreTrackedInBlockForm() {
        val ta = UiNode.newBuilder().setId("/note").setKind("textarea").setValue("first").setChange(true).build()
        val tabs = UiNode.newBuilder().setId("/mode").setKind("tabs").setValue("Board").addOptions("Board").addOptions("Table").setChange(true).build()
        val root = UiNode.newBuilder().setId("").setKind("column").addChildren(ta).addChildren(tabs).build()
        val form = BlockForm()
        form.sync(root)
        form.set("/note", "second\nline")
        form.set("/mode", "Table")
        val vals = form.values(root)
        assertEquals("second\nline", vals["/note"])
        assertEquals("Table", vals["/mode"])
    }

    @Test
    fun checkboxRadioAndSliderValuesAreTrackedInBlockForm() {
        val cb = UiNode.newBuilder().setId("/cb").setKind("checkbox").setCheck("off").setValue("off").build()
        val radio = UiNode.newBuilder().setId("/rad").setKind("radio").setValue("A").addOptions("A").addOptions("B").build()
        val slider = UiNode.newBuilder().setId("/sl").setKind("slider").setValue("10").setMin(0.0).setMax(100.0).build()
        val root = UiNode.newBuilder().setId("").setKind("column").addChildren(cb).addChildren(radio).addChildren(slider).build()
        val form = BlockForm()
        form.sync(root)
        form.set("/cb", "on")
        form.set("/rad", "B")
        form.set("/sl", "42")
        val vals = form.values(root)
        assertEquals("on", vals["/cb"])
        assertEquals("B", vals["/rad"])
        assertEquals("42", vals["/sl"])
    }

    @Test
    fun collapsibleAndTreeItemExpansionIsTrackedOutsideFormValues() {
        val leaf = UiNode.newBuilder().setId("/tree/d1/n1").setKind("tree_item").setText("Intro").setChecked(true).build()
        val folder = UiNode.newBuilder().setId("/tree/d1").setKind("tree_item").setText("Docs").setChecked(true).addChildren(leaf).build()
        val treeNode = UiNode.newBuilder().setId("/tree").setKind("tree").addChildren(folder).build()
        val section = UiNode.newBuilder().setId("/sec").setKind("collapsible").setText("Tags").setChecked(false).build()
        val root = UiNode.newBuilder().setId("").setKind("column").addChildren(treeNode).addChildren(section).build()

        val form = BlockForm()
        form.sync(root)
        assertTrue(form.isExpanded(folder))
        assertFalse(form.isExpanded(section))
        // User toggles locally; unrelated sync keeps local state.
        form.setExpanded("/sec", true)
        form.setExpanded("/tree/d1", false)
        form.sync(root)
        assertTrue(form.isExpanded(section))
        assertFalse(form.isExpanded(folder))
        // Server flipping checked overrides local state.
        val updatedSection = section.toBuilder().setChecked(true).build()
        val updatedRoot = UiNode.newBuilder().setId("").setKind("column").addChildren(treeNode).addChildren(updatedSection).build()
        form.sync(updatedRoot)
        assertTrue(form.isExpanded(updatedSection))
        // Never leaks into BlockEvent.values.
        assertTrue(form.values(updatedRoot).isEmpty())
    }

    @Test
    fun emptyOrLazyTreeItemWithChangeTracksExpansionInBlockForm() {
        val emptyDir = UiNode.newBuilder().setId("/tree/empty").setKind("tree_item").setText("New Folder")
            .setChecked(true).setChange(true).build()
        val lazyDir = UiNode.newBuilder().setId("/tree/lazy").setKind("tree_item").setText("Lazy")
            .setChecked(false).setChange(true).build()
        val root = UiNode.newBuilder().setId("").setKind("tree").addChildren(emptyDir).addChildren(lazyDir).build()

        val form = BlockForm()
        form.sync(root)
        assertTrue(form.isExpanded(emptyDir))
        assertFalse(form.isExpanded(lazyDir))

        // User collapses emptyDir and expands lazyDir; unrelated sync preserves local state.
        form.setExpanded("/tree/empty", false)
        form.setExpanded("/tree/lazy", true)
        form.sync(root)
        assertFalse(form.isExpanded(emptyDir))
        assertTrue(form.isExpanded(lazyDir))

        // Server flipping lazyDir checked=true -> false resets it.
        val updatedLazy = lazyDir.toBuilder().setChecked(true).build()
        val updatedRoot = UiNode.newBuilder().setId("").setKind("tree").addChildren(emptyDir).addChildren(updatedLazy).build()
        form.sync(updatedRoot)
        assertTrue(form.isExpanded(updatedLazy))
        assertTrue(form.values(updatedRoot).isEmpty())
    }

    private val shown = BlockState(BlockUpdate.newBuilder().setTree(tree("a")).build(), tree("a"))

    /** A page coming back with the link down keeps its tree, with why. */
    @Test
    fun aBrokenStreamKeepsTheTreeShown() = runBlocking {
        val got = followUpdates(shown) { failing(IOException("no route")) }.first()
        assertEquals(tree("a"), got.tree)
        assertEquals("no route", got.broken)
        assertFalse(got.missing)
    }

    /** A plugin the computer does not have ends the flow, where a stream that breaks is tried again. */
    @Test
    fun aMissingPluginIsNotTriedAgain() = runBlocking {
        var watched = 0
        val got = withTimeout(5_000) {
            followUpdates(BlockState()) {
                watched++
                failing(MakoException("no plugin x on this node", MakoException.NO_PLUGIN))
            }.toList()
        }
        assertEquals(1, watched)
        assertEquals(1, got.size)
        assertTrue(got.single().missing)
    }

    @Test
    fun followUpdatesPreservesScopeFromBlockUpdate() = runBlocking {
        val scoped = BlockUpdate.newBuilder()
            .setBlock("plugin:kanban/board")
            .setScope("project:p1")
            .setTree(tree("v1"))
            .setGone(true)
            .build()
        val got = followUpdates(BlockState()) {
            flow { emit(scoped) }
        }.toList()
        assertEquals(1, got.size)
        assertEquals("project:p1", got.single().update?.scope)
        assertEquals(tree("v1"), got.single().tree)
    }

    private fun failing(e: Exception): Flow<BlockUpdate> = flow { throw e }
}
