package dev.ironpark.mako.ui

import androidx.compose.ui.state.ToggleableState
import dev.ironpark.mako.v2.UiCanvasCommand
import dev.ironpark.mako.v2.UiRow
import dev.ironpark.mako.v2.UiTimelineLane
import dev.ironpark.mako.v2.UiTimelineSpan
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class BlockViewsV2Test {
    @Test
    fun computeDagGraphLaysOutLinearAndMergeCommits() {
        val rows = listOf(
            UiRow.newBuilder().setId("c4").addParents("c3").addParents("b1").setText("Merge feature").build(),
            UiRow.newBuilder().setId("b1").addParents("c2").setText("Feature work").build(),
            UiRow.newBuilder().setId("c3").addParents("c2").setText("Main work").build(),
            UiRow.newBuilder().setId("c2").addParents("c1").setText("Base").build(),
            UiRow.newBuilder().setId("c1").setText("Init").build(),
        )
        val graph = computeDagGraph(rows)
        assertEquals(rows.size, graph.size)
        // Merge commit starts on lane 0 and spawns a second lane for b1.
        assertEquals(0, graph[0].col)
        assertTrue(graph[0].lanes >= 2)
        // Feature commit b1 lives on lane 1.
        assertEquals(1, graph[1].col)
        // Overall lane count is bounded within [2, 8].
        val laneCount = dagGraphLaneCount(graph)
        assertTrue("laneCount=$laneCount", laneCount in 2..8)
    }

    @Test
    fun hitTestCanvasCommandPicksTopMostMatchingShape() {
        val commands = listOf(
            UiCanvasCommand.newBuilder().setOp("rect").setX(10.0).setY(10.0).setW(100.0).setH(80.0).setHitId("bg").build(),
            UiCanvasCommand.newBuilder().setOp("circle").setX(50.0).setY(50.0).setR(15.0).setHitId("dot").build(),
            UiCanvasCommand.newBuilder().setOp("rect").setX(0.0).setY(0.0).setW(200.0).setH(200.0).build(), // no hitId
        )
        assertEquals("dot", hitTestCanvasCommand(commands, 52f, 48f))
        assertEquals("bg", hitTestCanvasCommand(commands, 15f, 15f))
        assertEquals("", hitTestCanvasCommand(commands, 190f, 190f))
    }

    @Test
    fun timelineFormattingAndBounds() {
        assertEquals("250ms", formatTimelineMs(250.0))
        assertEquals("1.5s", formatTimelineMs(1500.0))
        assertEquals("2:05", formatTimelineMs(125_000.0))
        assertEquals("1:01:05", formatTimelineMs(3_665_000.0))
        assertEquals("0s", formatTimelineMs(Double.NaN))

        val empty = computeTimelineBounds(emptyList())
        assertFalse(empty.hasSpans)
        assertTrue(empty.totalMs > 0.0)

        val lanes = listOf(
            UiTimelineLane.newBuilder()
                .setId("l1")
                .addSpans(UiTimelineSpan.newBuilder().setId("s1").setStartMs(100.0).setEndMs(500.0).build())
                .addSpans(UiTimelineSpan.newBuilder().setId("s2").setStartMs(400.0).setEndMs(900.0).build())
                .build(),
        )
        val bounds = computeTimelineBounds(lanes)
        assertTrue(bounds.hasSpans)
        assertEquals(100.0, bounds.minMs, 0.001)
        assertEquals(900.0, bounds.maxMs, 0.001)
        assertEquals(800.0, bounds.totalMs, 0.001)
    }

    @Test
    fun sliderFormattingAndTriStateCheckboxHelpers() {
        assertEquals("42", formatSliderValue(42.3, 1.0))
        assertEquals("2.5", formatSliderValue(2.5, 0.5))
        assertEquals("0", formatSliderValue(Double.NaN, 1.0))

        assertEquals(ToggleableState.On, checkToToggleState("on", false))
        assertEquals(ToggleableState.Off, checkToToggleState("off", true))
        assertEquals(ToggleableState.Indeterminate, checkToToggleState("mixed", false))
        assertEquals(ToggleableState.On, checkToToggleState("", true))
        assertEquals(ToggleableState.Off, checkToToggleState("", false))

        assertEquals("off", nextCheckState(ToggleableState.On))
        assertEquals("on", nextCheckState(ToggleableState.Off))
        assertEquals("on", nextCheckState(ToggleableState.Indeterminate))
    }
}
