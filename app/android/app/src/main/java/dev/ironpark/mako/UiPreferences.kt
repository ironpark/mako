package dev.ironpark.mako

import android.content.Context
import android.content.SharedPreferences
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow

/** Theme override chosen in Settings; System follows the device dark mode. */
internal enum class ThemeMode(val key: String) {
    System("system"),
    Light("light"),
    Dark("dark");

    companion object {
        fun fromKey(raw: String?): ThemeMode =
            entries.firstOrNull { it.key.equals(raw?.trim(), ignoreCase = true) } ?: System
    }
}

/**
 * Five-level tool call verbosity matching the desktop GUI's ToolActivity
 * (verbose, compact, balanced, quiet, ghost).
 */
internal enum class ToolActivityLevel(val key: String) {
    Verbose("verbose"),
    Compact("compact"),
    Balanced("balanced"),
    Quiet("quiet"),
    Ghost("ghost");

    companion object {
        fun fromKey(raw: String?): ToolActivityLevel =
            entries.firstOrNull { it.key.equals(raw?.trim(), ignoreCase = true) } ?: Balanced
    }
}

internal data class UiOptions(
    val theme: ThemeMode = ThemeMode.System,
    val toolActivity: ToolActivityLevel = ToolActivityLevel.Balanced,
)

internal class UiPreferences(private val preferences: SharedPreferences) {
    constructor(context: Context) : this(context.getSharedPreferences("ui_prefs", Context.MODE_PRIVATE))

    private val current = MutableStateFlow(
        UiOptions(
            theme = ThemeMode.fromKey(preferences.getString(KEY_THEME, null)),
            toolActivity = ToolActivityLevel.fromKey(preferences.getString(KEY_TOOL_ACTIVITY, null)),
        ),
    )
    val options = current.asStateFlow()

    fun update(value: UiOptions) {
        preferences.edit()
            .putString(KEY_THEME, value.theme.key)
            .putString(KEY_TOOL_ACTIVITY, value.toolActivity.key)
            .apply()
        current.value = value
    }

    companion object {
        private const val KEY_THEME = "theme"
        private const val KEY_TOOL_ACTIVITY = "tool_activity"
    }
}
