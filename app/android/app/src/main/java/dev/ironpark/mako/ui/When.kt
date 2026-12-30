package dev.ironpark.mako.ui

import android.text.format.DateUtils
import androidx.compose.foundation.layout.size
import androidx.compose.runtime.Composable
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import dev.ironpark.mako.R
import dev.ironpark.mako.of
import dev.ironpark.mako.v2.Routine
import java.time.DayOfWeek
import java.time.Instant
import java.time.ZoneId
import java.time.format.TextStyle

/** Schedule is a cron expression that can be said in words: a time of day, on some days of the week. */
internal data class Schedule(val days: Set<DayOfWeek>, val hour: Int, val minute: Int)

private val Weekdays = DayOfWeek.entries.take(5).toSet()

/** Reads [cron] as a [Schedule], or null where it is more than one time a day or goes by the date: that is shown as it is written. */
internal fun readSchedule(cron: String): Schedule? {
    val fields = cron.trim().split(Regex("\\s+"))
    if (fields.size != 5 || fields[2] != "*" || fields[3] != "*") return null
    val minute = fields[0].cronNumber(0..59) ?: return null
    val hour = fields[1].cronNumber(0..23) ?: return null
    return Schedule(cronDays(fields[4]) ?: return null, hour, minute)
}

private fun String.cronNumber(within: IntRange): Int? =
    takeIf { it.length in 1..2 && it.all { c -> c in '0'..'9' } }?.toInt()?.takeIf { it in within }

private fun cronDays(field: String): Set<DayOfWeek>? {
    if (field == "*") return DayOfWeek.entries.toSet()
    val days = field.split(",").flatMap { part ->
        val ends = part.split("-").map { it.cronNumber(0..7) ?: return null }
        when {
            ends.size == 1 -> ends
            ends.size == 2 && ends[0] <= ends[1] -> (ends[0]..ends[1]).toList()
            else -> return null
        }
    }
    // Sunday is 0 and 7 alike.
    return days.map { if (it == 0) DayOfWeek.SUNDAY else DayOfWeek.of(it) }.toSet()
}

/** When a routine runs, in words where there are any for it. */
@Composable
internal fun routineTrigger(r: Routine): String = when (r.trigger) {
    "cron" -> scheduleText(r.schedule)
    "forge_pr_opened" -> stringResource(R.string.routine_trigger_pr)
    "forge_ci_failed" -> stringResource(R.string.routine_trigger_ci)
    else -> r.trigger
}

@Composable
private fun scheduleText(cron: String): String {
    when (cron.trim()) {
        "" -> return stringResource(R.string.routine_trigger_cron)
        "@hourly" -> return stringResource(R.string.every_hour)
        "@daily", "@midnight" -> return stringResource(R.string.every_day_at, "00:00")
        "@weekly" -> return stringResource(R.string.on_days_at, dayNames(setOf(DayOfWeek.SUNDAY)), "00:00")
    }
    val s = readSchedule(cron) ?: return cron
    val time = "%02d:%02d".format(s.hour, s.minute)
    return when (s.days) {
        DayOfWeek.entries.toSet() -> stringResource(R.string.every_day_at, time)
        Weekdays -> stringResource(R.string.on_weekdays_at, time)
        else -> stringResource(R.string.on_days_at, dayNames(s.days), time)
    }
}

@Composable
private fun dayNames(days: Set<DayOfWeek>): String {
    val locale = LocalConfiguration.current.locales[0]
    return days.sorted().joinToString(", ") { it.getDisplayName(TextStyle.SHORT, locale) }
}

/** When a limit starts over, at [seconds] since the epoch: how long until then today, else the day and the time. */
@Composable
internal fun resetText(seconds: Long, nowMs: Long = System.currentTimeMillis()): String {
    val minutes = ((seconds - nowMs / 1000) / 60).toInt()
    return when {
        seconds <= nowMs / 1000 -> ""
        minutes < 60 -> stringResource(R.string.in_minutes, minutes.coerceAtLeast(1))
        minutes < 24 * 60 -> stringResource(R.string.in_hours_minutes, minutes / 60, minutes % 60)
        else -> {
            val day = Instant.ofEpochSecond(seconds).atZone(ZoneId.systemDefault()).dayOfWeek
            "${day.getDisplayName(TextStyle.FULL, LocalConfiguration.current.locales[0])} ${DateUtils.formatDateTime(LocalContext.current, seconds * 1000, DateUtils.FORMAT_SHOW_TIME)}"
        }
    }
}
