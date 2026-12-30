package dev.ironpark.mako.ui

import org.junit.Assert.assertEquals
import org.junit.Test

class NavTransitionTest {
    @Test fun popTransitionKindMatchesRouteClass() {
        assertEquals(PopTransitionKind.Modal, popTransitionKind("scan", "home"))
        assertEquals(PopTransitionKind.Modal, popTransitionKind("scan", "session/{id}"))
        assertEquals(
            PopTransitionKind.Modal,
            popTransitionKind(
                "new?project={project}&node={node}&folder={folder}&prompt={prompt}&worktree={worktree}&branch={branch}&base={base}&start={start}",
                "project?key={key}",
            ),
        )
        assertEquals(PopTransitionKind.SharedToHome, popTransitionKind("project?key={key}", "home"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("project?key={key}", "routines?node={node}"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("session/{id}", "home"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("notifications", "home"))
        assertEquals(PopTransitionKind.Drill, popTransitionKind("files/{node}/{root}?section={section}", "project?key={key}"))
    }
}
