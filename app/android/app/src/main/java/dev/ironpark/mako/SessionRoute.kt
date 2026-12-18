package dev.ironpark.mako

import dev.ironpark.mako.v2.Node

// Link describes only the direct connection. A request can still go through
// another computer while that link is down or being re-established.
internal fun Node.hasSessionRoute(): Boolean =
    hops > 0 || (trustsUs && link != Mesh.LINK_DOWN && link != Mesh.LINK_LINKING)

internal fun Node.sessionOffline(): Boolean = link == Mesh.LINK_DOWN && !hasSessionRoute()
