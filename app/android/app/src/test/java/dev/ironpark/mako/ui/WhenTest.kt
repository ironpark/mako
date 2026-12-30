package dev.ironpark.mako.ui

import java.time.DayOfWeek.FRIDAY
import java.time.DayOfWeek.MONDAY
import java.time.DayOfWeek.SATURDAY
import java.time.DayOfWeek.SUNDAY
import java.time.DayOfWeek.WEDNESDAY
import kotlin.random.Random
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class WhenTest {
    @Test
    fun readsWhatRunsOnceADay() {
        assertEquals(7, readSchedule("0 9 * * *")!!.days.size)
        assertEquals(Schedule(setOf(MONDAY), 6, 0), readSchedule("0 6 * * 1"))
        assertEquals(Schedule(setOf(MONDAY, WEDNESDAY, FRIDAY, SATURDAY), 18, 5), readSchedule(" 5 18  * * 1,3,5-6 "))
        // Sunday is 0 and 7 alike.
        assertEquals(readSchedule("0 0 * * 0"), readSchedule("0 0 * * 7"))
        assertEquals(setOf(SATURDAY, SUNDAY), readSchedule("0 0 * * 6-7")!!.days)
    }

    @Test
    fun leavesTheRestAsItIsWritten() {
        for (cron in listOf("", "@every 30m", "*/5 * * * *", "0 9-17 * * *", "0 9 1 * *", "0 9 * 1 *", "60 9 * * *", "0 24 * * *", "0 9 * * 8", "0 9 * * 5-1", "0 9 * * MON", "0 9 * * 1-2-3", "0 9 * * ,", "-1 9 * * *"))
            assertNull(cron, readSchedule(cron))
    }

    @Test
    fun neverFailsAndNeverReadsATimeThatIsNone() {
        val random = Random(7)
        val alphabet = "0123456789*,-/ @a"
        repeat(200_000) {
            val cron = if (it % 2 == 0) String(CharArray(random.nextInt(14)) { alphabet.random(random) })
            else List(5) { listOf("*", "0", "7", "23", "59", "61", "1-5", "0,6", "-", "1-").random(random) }.joinToString(" ")
            readSchedule(cron)?.let { s -> assertTrue(cron, s.hour in 0..23 && s.minute in 0..59 && s.days.isNotEmpty()) }
        }
    }
}
