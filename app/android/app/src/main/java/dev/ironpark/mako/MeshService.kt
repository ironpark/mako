package dev.ironpark.mako

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import dev.ironpark.mako.core.mobile.Mobile
import dev.ironpark.mako.ui.label
import dev.ironpark.mako.ui.plans
import dev.ironpark.mako.ui.wantsSecret
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch

/**
 * MeshService keeps the node running while the app is away, and says when
 * an agent on the mesh waits for an answer, or has finished. It holds the
 * Wi-Fi's multicast open for the node's mDNS, which finds the computers on
 * the network.
 */
class MeshService : Service() {
    private var job: Job? = null
    private var multicast: WifiManager.MulticastLock? = null
    private var networkMonitor: AndroidNetworkMonitor? = null

    /** What was last seen of each session: its approval and its status. */
    private val seen = NoticeTracker()

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        channels(this)
        ServiceCompat.startForeground(
            this, ONGOING, ongoing(0),
            if (Build.VERSION.SDK_INT >= 34) ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE else 0,
        )
        multicast = (applicationContext.getSystemService(WIFI_SERVICE) as WifiManager).createMulticastLock("mako").apply {
            setReferenceCounted(false)
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            stopServiceComponents()
            mako.mesh.stop()
            stopSelf(startId)
            return START_NOT_STICKY
        }
        ensureStarted()
        return START_STICKY
    }

    override fun onDestroy() {
        stopServiceComponents()
        multicast = null
        super.onDestroy()
    }

    private fun ensureStarted() {
        val app = mako
        if (networkMonitor == null) {
            val monitor = AndroidNetworkMonitor(applicationContext, app.scope)
            networkMonitor = monitor
            Mobile.setSocketBinder(monitor.socketBinder)
            monitor.start()
        }
        app.mesh.start()
        if (job?.isActive != true) {
            job = app.scope.launch {
                launch {
                    app.mesh.nodes.map { nodes -> nodes.count { it.trustsUs } }.distinctUntilChanged().collect {
                        notify(NotificationManagerCompat.from(this@MeshService), ONGOING, ongoing(it))
                    }
                }
                launch {
                    combine(app.foreground, app.mesh.nodes) { fg, nodes ->
                        needsMulticastLock(fg, nodes)
                    }.distinctUntilChanged().collect { need ->
                        updateMulticastLock(need)
                    }
                }
                combine(app.mesh.sessions, app.foreground, app.notificationPreferences.options) { sessions, fg, options ->
                    Triple(sessions, fg, options)
                }.collect { (sessions, fg, options) -> notice(sessions, fg, options) }
            }
        }
    }

    private fun stopServiceComponents() {
        job?.cancel()
        job = null
        networkMonitor?.stop()
        networkMonitor = null
        Mobile.setSocketBinder(null)
        multicast?.let { lock ->
            synchronized(lock) {
                if (lock.isHeld) lock.release()
            }
        }
    }

    private fun updateMulticastLock(acquire: Boolean) {
        val lock = multicast ?: return
        synchronized(lock) {
            if (acquire) {
                if (!lock.isHeld) lock.acquire()
            } else {
                if (lock.isHeld) lock.release()
            }
        }
    }

    /** Notifies of the approvals asked for, and the turns ended, since last. */
    private fun notice(sessions: List<SessionInfo>, foreground: Boolean, options: NotificationOptions) {
        val nm = NotificationManagerCompat.from(this)
        for (change in seen.update(sessions)) {
            val s = change.session
            val kind = change.kind
            if (kind == null || !options.allows(kind, foreground)) nm.cancel(s.id, AGENT_NOTICE_ID)
            else notify(nm, AGENT_NOTICE_ID, if (kind == NoticeKind.Approval) approvalNotice(s) else turnNotice(s), tag = s.id)
        }
        // Applying a setting also removes an alert that was already visible.
        for (s in sessions) {
            val kind = seen.kind(s)
            if (!options.enabled || kind != null && !options.allows(kind, foreground)) nm.cancel(s.id, AGENT_NOTICE_ID)
        }
    }

    private fun notify(nm: NotificationManagerCompat, id: Int, n: Notification, tag: String? = null) {
        if (Build.VERSION.SDK_INT < 33 ||
            ContextCompat.checkSelfPermission(this, android.Manifest.permission.POST_NOTIFICATIONS) ==
            android.content.pm.PackageManager.PERMISSION_GRANTED
        ) {
            if (tag != null) nm.notify(tag, id, n) else nm.notify(id, n)
        }
    }

    /**
     * The approval asked for: allowed or denied from the notice, or, for
     * questions, opened to be answered in the session. A secret is opened to
     * be typed into its card, never allowed from here.
     */
    private fun approvalNotice(s: SessionInfo): Notification {
        val who = sessionLabel(s)
        val questions = s.approval.questionsList
        val secret = s.wantsSecret()
        val text = when {
            secret -> getString(R.string.notice_secret_text, s.approval.detail)
            else -> questions.firstOrNull()?.question ?: s.approval.detail
        }
        val notice = NotificationCompat.Builder(this, AGENTS)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(
                when {
                    secret -> getString(R.string.notice_secret, who)
                    questions.isNotEmpty() -> getString(R.string.notice_question, who)
                    s.plans() -> getString(R.string.notice_plan, who)
                    else -> getString(R.string.notice_approval, who, s.approval.tool)
                }
            )
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText(text))
            .setContentIntent(MainActivity.openSession(this, s))
            .setAutoCancel(true)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
        // A plan is approved into a mode, which wants it read first; a
        // secret is typed, in its card: noticeDecisions.
        for (decision in noticeDecisions(s)) {
            val label = getString(if (decision == "allow") R.string.allow else R.string.deny)
            notice.addAction(0, label, ApprovalReceiver.intent(this, s, decision))
        }
        return notice.build()
    }

    private fun turnNotice(s: SessionInfo): Notification {
        if (s.hasAuthError()) {
            val title = s.authError.summary.ifEmpty { getString(R.string.auth_error_title) }
            val body = s.authError.guidance.ifEmpty { s.title.ifEmpty { s.project } }
            return NotificationCompat.Builder(this, AGENTS)
                .setSmallIcon(R.drawable.ic_notification)
                .setContentTitle("${sessionLabel(s)}: $title")
                .setContentText(body)
                .setStyle(NotificationCompat.BigTextStyle().bigText(body))
                .setContentIntent(MainActivity.openSession(this, s))
                .setAutoCancel(true)
                .setPriority(NotificationCompat.PRIORITY_HIGH)
                .build()
        }
        val titleRes = when (s.status) {
            "error" -> R.string.notice_error
            "waiting" -> R.string.notice_waiting
            else -> R.string.notice_done
        }
        val body = if (s.hasProgramStatus()) {
            val ps = s.programStatus
            val label = ps.title.trim().ifEmpty { ps.app.trim() }
            val msg = ps.message.trim()
            when {
                msg.isNotEmpty() && label.isNotEmpty() && !label.equals(msg, ignoreCase = true) -> "$label: $msg"
                msg.isNotEmpty() -> msg
                label.isNotEmpty() -> label
                else -> s.title.ifEmpty { s.project }
            }
        } else {
            s.title.ifEmpty { s.project }
        }
        return NotificationCompat.Builder(this, AGENTS)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(getString(titleRes, sessionLabel(s)))
            .setContentText(body)
            .setContentIntent(MainActivity.openSession(this, s))
            .setAutoCancel(true)
            .build()
    }

    private fun sessionLabel(s: SessionInfo): String =
        "${s.label()} · ${mako.mesh.nodeName(s.nodeId)}"

    private fun ongoing(linked: Int): Notification {
        val stop = PendingIntent.getService(
            this, 0, Intent(this, MeshService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE,
        )
        return NotificationCompat.Builder(this, LINK)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(getString(R.string.app_name))
            .setContentText(resources.getQuantityString(R.plurals.linked_computers, linked, linked))
            .setContentIntent(MainActivity.open(this))
            .setOngoing(true)
            .setSilent(true)
            .addAction(0, getString(R.string.disconnect), stop)
            .build()
    }

    companion object {
        private const val ONGOING = 1
        internal const val AGENT_NOTICE_ID = 2
        private const val LINK = "link"
        private const val AGENTS = "agents"
        private const val ACTION_STOP = "dev.ironpark.mako.STOP"

        /**
         * Holds the Wi-Fi multicast lock only while the app is foregrounded or
         * no trusted computer is linked yet (still discovering peers via mDNS).
         */
        internal fun needsMulticastLock(foreground: Boolean, nodes: List<Node>): Boolean =
            foreground || nodes.none { it.trustsUs }

        /**
         * The decisions an approval's notice offers, as its actions: allow
         * and deny for a call; deny alone for a secret, which is typed in
         * its card in the session the notice opens; none for questions and
         * plans, which want answering or reading there first.
         */
        internal fun noticeDecisions(s: SessionInfo): List<String> = when {
            !s.hasApproval() || s.approval.questionsCount > 0 || s.plans() -> emptyList()
            s.wantsSecret() -> listOf("deny")
            else -> listOf("allow", "deny")
        }

        fun start(context: Context) {
            ContextCompat.startForegroundService(context, Intent(context, MeshService::class.java))
        }

        private fun channels(context: Context) {
            val nm = context.getSystemService(NotificationManager::class.java)
            nm.createNotificationChannel(
                NotificationChannel(LINK, context.getString(R.string.channel_link), NotificationManager.IMPORTANCE_MIN)
            )
            nm.createNotificationChannel(
                NotificationChannel(AGENTS, context.getString(R.string.channel_agents), NotificationManager.IMPORTANCE_HIGH)
            )
        }
    }
}
