# AGENTS.md
- Prioritize Root-Cause Fixes: When resolving issues, favor structural or pattern-level improvements that address the root cause over temporary workarounds or excessive defensive code.
- Embrace Breaking Changes for Superior Solutions: Do not cling to backward compatibility at the cost of awkward workarounds. When a clearly superior architectural or design solution exists, actively consider introducing breaking changes.
- Follow Idiomatic Patterns: Adhere to the language's idiomatic expressions and standard design patterns.
- Prioritize Technical Debt Reduction: Treat reducing technical debt and improving code quality as the highest priority.
- Focus on Meaningful & Fuzz Testing: Do not write tests just for the sake of testing or coverage metrics. Validate real behavior, and leverage fuzz testing where edge-case discovery matters (e.g., parsing, input handling, state transitions).