package dev.ironpark.mako

import dev.ironpark.mako.ui.*
import dev.ironpark.mako.v2.AgentInfo
import dev.ironpark.mako.v2.AgentMessage
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.MetaPromptInfo
import dev.ironpark.mako.v2.Node
import org.junit.Assert.*
import org.junit.Test

class DesktopParityFeaturesTest {

    @Test
    fun themeAndToolActivityKeyParsing() {
        assertEquals(ThemeMode.System, ThemeMode.fromKey(null))
        assertEquals(ThemeMode.System, ThemeMode.fromKey("invalid"))
        assertEquals(ThemeMode.Light, ThemeMode.fromKey("LIGHT"))
        assertEquals(ThemeMode.Dark, ThemeMode.fromKey(" dark "))

        assertEquals(ToolActivityLevel.Balanced, ToolActivityLevel.fromKey(null))
        assertEquals(ToolActivityLevel.Verbose, ToolActivityLevel.fromKey("verbose"))
        assertEquals(ToolActivityLevel.Compact, ToolActivityLevel.fromKey("COMPACT"))
        assertEquals(ToolActivityLevel.Quiet, ToolActivityLevel.fromKey("quiet"))
        assertEquals(ToolActivityLevel.Ghost, ToolActivityLevel.fromKey("ghost"))
    }

    @Test
    fun toolRunPresentationRespectsFiveLevelsAndFocusOverride() {
        val okTool = ChatMessage.newBuilder().setRole("tool").setTool("Read").setText("a.go").build()
        val errTool = ChatMessage.newBuilder().setRole("tool").setTool("Bash").setError(true).setText("fail").build()
        val liveTool = ChatMessage.newBuilder().setRole("tool").setTool("Bash").setPending(true).setText("run").build()

        val doneTurn = ChatTurn("t1", listOf(okTool, okTool), folded = true)
        val errTurn = ChatTurn("t2", listOf(okTool, errTool), folded = true)
        val liveTurn = ChatTurn("t3", listOf(liveTool), folded = false)

        assertEquals(ToolRunPresentation.Expanded, toolRunPresentation(doneTurn, ToolActivityLevel.Verbose, false))
        assertEquals(ToolRunPresentation.Grouped, toolRunPresentation(doneTurn, ToolActivityLevel.Compact, false))
        assertEquals(ToolRunPresentation.Card, toolRunPresentation(doneTurn, ToolActivityLevel.Balanced, false))
        assertEquals(ToolRunPresentation.Footer, toolRunPresentation(doneTurn, ToolActivityLevel.Quiet, false))
        assertEquals(ToolRunPresentation.Hidden, toolRunPresentation(doneTurn, ToolActivityLevel.Ghost, false))

        // Errors, live pending calls, and focused search hits are always revealed even in Quiet/Ghost modes.
        assertEquals(ToolRunPresentation.Card, toolRunPresentation(errTurn, ToolActivityLevel.Ghost, false))
        assertEquals(ToolRunPresentation.Card, toolRunPresentation(liveTurn, ToolActivityLevel.Ghost, false))
        assertEquals(ToolRunPresentation.Card, toolRunPresentation(doneTurn, ToolActivityLevel.Ghost, true))
        assertEquals(ToolRunPresentation.Card, toolRunPresentation(doneTurn, ToolActivityLevel.Quiet, true))
    }

    @Test
    fun groupCompactToolsMergesAdjacentSameTool() {
        val msgs = listOf(
            ChatMessage.newBuilder().setRole("tool").setTool("Read").build(),
            ChatMessage.newBuilder().setRole("tool").setTool("Read").build(),
            ChatMessage.newBuilder().setRole("tool").setTool("Bash").setError(true).build(),
            ChatMessage.newBuilder().setRole("tool").setTool("Read").setPending(true).build(),
        )
        val groups = groupCompactTools(msgs)
        assertEquals(3, groups.size)
        assertEquals("Read", groups[0].name)
        assertEquals(2, groups[0].count)
        assertEquals(0, groups[0].failed)
        assertEquals("Bash", groups[1].name)
        assertEquals(1, groups[1].failed)
        assertEquals("Read", groups[2].name)
        assertTrue(groups[2].pending)
    }

    @Test
    fun escapeSingleTildesPreservesDoubleTildesAndCodeBlocks() {
        assertEquals("takes \\~10ms to \\~20ms", escapeSingleTildes("takes ~10ms to ~20ms"))
        assertEquals("~~deleted~~ and \\~approx\\~", escapeSingleTildes("~~deleted~~ and ~approx~"))
        // Inline code spans stay verbatim.
        assertEquals("run `echo ~user` for \\~5s", escapeSingleTildes("run `echo ~user` for ~5s"))
        // Fenced code blocks stay verbatim.
        val fenced = "before ~x~\n```sh\ncd ~/proj\n```\nafter ~~strike~~"
        assertEquals("before \\~x\\~\n```sh\ncd ~/proj\n```\nafter ~~strike~~", escapeSingleTildes(fenced))
        // Tilde code fences also stay verbatim.
        val tildeFence = "~~~\n~raw~\n~~~\nout ~1~"
        assertEquals("~~~\n~raw~\n~~~\nout \\~1\\~", escapeSingleTildes(tildeFence))
    }

    @Test
    fun chatHitsToolPrefixFiltersStrictlyAndExcludesSecrets() {
        val user = ChatMessage.newBuilder().setRole("user").setText("run grep now").build()
        val bash = ChatMessage.newBuilder().setRole("tool").setTool("Bash").setDetail("grep foo").build()
        val secret = ChatMessage.newBuilder().setRole("tool").setKind("secret").setTool("request_secret").setDetail("grep secret").build()
        val turns = listOf(
            ChatTurn("u1", listOf(user), folded = false),
            ChatTurn("t1", listOf(bash, secret), folded = true),
        )

        val toolHits = chatHits(turns, "tool:grep")
        assertEquals(1, toolHits.size)
        assertEquals("t1", toolHits[0].key)
        assertEquals(0, toolHits[0].index)

        val allTools = chatHits(turns, "tool:")
        assertEquals(1, allTools.size)
        assertEquals("t1", allTools[0].key)
    }

    @Test
    fun metaPromptInvocationAndFiltering() {
        assertEquals("review" to "", parseMetaPromptInvocation("//review"))
        assertEquals("review" to "--strict main", parseMetaPromptInvocation("  //review --strict main  "))
        assertNull(parseMetaPromptInvocation("/slash"))
        assertNull(parseMetaPromptInvocation("//"))
        assertNull(parseMetaPromptInvocation("//bad!name"))

        val prompts = listOf(
            MetaPromptInfo.newBuilder().setName("review").setDescription("Code review").setScope("project").build(),
            MetaPromptInfo.newBuilder().setName("release").setDescription("Cut release").setScope("user").build(),
            MetaPromptInfo.newBuilder().setName("broken").setParseError("syntax").build(),
        )
        assertEquals(listOf("review", "release"), matchingMetaPrompts("//re", prompts).map { it.name })
        assertEquals(listOf("review"), matchingMetaPrompts("//rev", prompts).map { it.name })
        assertTrue(matchingMetaPrompts("//review extra", prompts).isEmpty())
    }

    @Test
    fun atMentionDetectionAndReplacement() {
        val m1 = activeAtMention("check @main.go", "check @main.go".length)
        assertNotNull(m1)
        assertEquals(6, m1!!.start)
        assertEquals("main.go", m1.query)

        val (updated, cursor) = applyAtMention("check @main.go", m1, "cmd/mako/main.go")
        assertEquals("check @cmd/mako/main.go ", updated)
        assertEquals(updated.length, cursor)

        // Spaces in file paths are quoted.
        val (spaced, _) = applyAtMention("open @doc", activeAtMention("open @doc", 9)!!, "docs/my file.md")
        assertEquals("open @\"docs/my file.md\" ", spaced)

        // Double-@ or email is not treated as an @ mention.
        assertNull(activeAtMention("user@example.com", 16))
        assertNull(activeAtMention("@@foo", 5))
    }

    @Test
    fun switchAgentTargetsExcludesShellAndIncludesProfiles() {
        val node = Node.newBuilder()
            .addAgents(AgentInfo.newBuilder().setName("shell").build())
            .addAgents(AgentInfo.newBuilder().setName("claude").addProfiles("fast").build())
            .addAgents(AgentInfo.newBuilder().setName("codex").build())
            .build()
        val targets = switchAgentTargets(node, "claude", "")
        assertEquals(
            listOf("claude" to "", "claude" to "fast", "codex" to ""),
            targets,
        )
        assertEquals("16k", handoffBudgetLabel(16_000))
    }

    @Test
    fun mergeAgentMessagesDeduplicatesAndSorts() {
        val m1 = AgentMessage.newBuilder().setId(1L).setText("first").build()
        val m2Old = AgentMessage.newBuilder().setId(2L).setText("second").setState("pending").build()
        val m2New = AgentMessage.newBuilder().setId(2L).setText("second").setState("delivered").build()
        val m3 = AgentMessage.newBuilder().setId(3L).setText("third").build()
        val merged = mergeAgentMessages(listOf(m1, m2Old), listOf(m3, m2New))
        assertEquals(listOf(1L, 2L, 3L), merged.map { it.id })
        assertEquals("delivered", merged[1].state)
    }

    @Test
    fun processFormatters() {
        assertEquals("0 MB", formatRssBytes(0L))
        assertEquals("5.0 MB", formatRssBytes(5L * 1024 * 1024))
        assertEquals("128 MB", formatRssBytes(128L * 1024 * 1024))
        assertEquals("1.5 GB", formatRssBytes((1.5 * 1024 * 1024 * 1024).toLong()))
        assertEquals("0%", formatCpuPercent(0.01))
        assertEquals("12.3%", formatCpuPercent(12.34))
    }
}
