package dev.ironpark.mako.ui

import org.junit.Assert.assertEquals
import org.junit.Test

class NavTransitionTest {
    @Test fun popTransitionKindMatchesRouteClass() {
        assertEquals(PopTransitionKind.Modal, popTransitionKind("scan", "home"))
        assertEquals(PopTransitionKind.Modal, popTransitionKind("scan", "mesh"))
        assertEquals(
            PopTransitionKind.Modal,
            popTransitionKind(
                "new?project={project}&node={node}&folder={folder}&prompt={prompt}&worktree={worktree}&branch={branch}&base={base}&start={start}",
                "project?key={key}&tab={tab}",
            ),
        )
        assertEquals(PopTransitionKind.SharedToHome, popTransitionKind("project?key={key}&tab={tab}", "home"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("project?key={key}&tab={tab}", "routines?node={node}"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("settings", "home"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("notifications", "settings"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("files/{node}/{root}", "project?key={key}&tab={tab}"))
    }
}
