package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.MaterialTheme
import androidx.compose.ui.Modifier
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.junit4.v2.createComposeRule
import androidx.compose.ui.test.onAllNodesWithContentDescription
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithContentDescription
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.unit.dp
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test

class MathMessageTest {
    @get:Rule val compose = createComposeRule()

    /** Waits for the formula of tex to be drawn: it is read out as its TeX. */
    private fun awaitFormula(tex: String) {
        compose.waitUntil(15_000) { compose.onAllNodesWithContentDescription(tex).fetchSemanticsNodes().isNotEmpty() }
    }

    @Test fun formulasAreTypesetInALineAndOnLinesOfTheirOwn() {
        compose.setContent {
            MaterialTheme {
                Column(Modifier.width(320.dp).verticalScroll(rememberScrollState())) {
                    MarkdownMessage(
                        "The area \$\\pi r^2\$ and \\(y_1\\), for \$5 and \$10.\n\n" +
                            "\$\$\n\\int_0^1 x\\,dx\n= \\frac{1}{2}\n\$\$\n\n" +
                            "```math\ne^{i\\pi} + 1 = 0\n```\n",
                    )
                }
            }
        }
        awaitFormula("\\pi r^2")
        awaitFormula("y_1")
        awaitFormula("\\int_0^1 x\\,dx\n= \\frac{1}{2}")
        awaitFormula("e^{i\\pi} + 1 = 0")
        compose.onNodeWithContentDescription("\\pi r^2").assertIsDisplayed()
        // The money stays money, and the formulas' sources are not shown beside them.
        compose.onNodeWithText("for \$5 and \$10", substring = true).assertIsDisplayed()
        assertTrue(compose.onAllNodesWithText("\\int_0^1", substring = true).fetchSemanticsNodes().isEmpty())
    }

    @Test fun whatIsNotTeXShowsAsWrittenWithWhatIsWrong() {
        compose.setContent {
            MaterialTheme {
                Column(Modifier.width(320.dp)) {
                    MarkdownMessage("Broken \$\\frac{a}{\$ here.\n\n\$\$\n\\begin{matrix} a & b\n\$\$\n")
                }
            }
        }
        compose.waitUntil(15_000) { compose.onAllNodesWithText("Error", substring = true, ignoreCase = true).fetchSemanticsNodes().isNotEmpty() }
        compose.onNodeWithText("\\begin{matrix} a & b", substring = true).assertIsDisplayed()
        compose.onNodeWithText("\$\\frac{a}{\$", substring = true).assertIsDisplayed()
    }
}
