package dev.ironpark.mako.net

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test
import java.math.BigInteger
import java.security.KeyFactory
import java.security.PrivateKey
import java.security.spec.ECPrivateKeySpec
import javax.crypto.AEADBadTagException
import javax.crypto.Cipher
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

/**
 * The vectors come from Go, internal/secretseal: its TestAndroidVectorOpens
 * opens [SEALED], so that this side sealing to the same bytes is this side
 * sealing as the daemon opens.
 */
class SecretSealTest {
    private fun hex(s: String): ByteArray = ByteArray(s.length / 2) { s.substring(2 * it, 2 * it + 2).toInt(16).toByte() }

    private fun privateKey(scalar: String): PrivateKey =
        KeyFactory.getInstance("EC").generatePrivate(ECPrivateKeySpec(BigInteger(scalar, 16), SecretSeal.p256))

    /** Opens what [SecretSeal] sealed, as the daemon does. */
    private fun open(daemonPriv: PrivateKey, daemonPub: ByteArray, session: String, approval: String, sealed: ByteArray): ByteArray {
        val clientPub = sealed.copyOfRange(0, SecretSeal.PUB_LEN)
        val nonce = sealed.copyOfRange(SecretSeal.PUB_LEN, SecretSeal.PUB_LEN + SecretSeal.NONCE_LEN)
        val key = SecretSeal.deriveKey(SecretSeal.agree(daemonPriv, clientPub), clientPub, daemonPub)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, SecretKeySpec(key, "AES"), GCMParameterSpec(128, nonce))
        cipher.updateAAD(SecretSeal.aad(session, approval))
        return cipher.doFinal(sealed, SecretSeal.PUB_LEN + SecretSeal.NONCE_LEN, sealed.size - SecretSeal.PUB_LEN - SecretSeal.NONCE_LEN)
    }

    @Test fun sealsToTheBytesGoOpens() {
        val sealed = SecretSeal.seal(
            hex(DAEMON_PUB), SESSION, APPROVAL, SECRET.toByteArray(),
            privateKey(CLIENT_PRIV), hex(CLIENT_PUB), "mako-nonce12".toByteArray(),
        )
        assertEquals(SEALED, sealed.joinToString("") { "%02x".format(it) })
    }

    @Test fun derivesTheSharedSecretAndKeyGoDoes() {
        val shared = SecretSeal.agree(privateKey(CLIENT_PRIV), hex(DAEMON_PUB))
        assertArrayEquals(hex(SHARED), shared)
        assertArrayEquals(hex(SHARED), SecretSeal.agree(privateKey(DAEMON_PRIV), hex(CLIENT_PUB)))
        assertArrayEquals(hex(KEY), SecretSeal.deriveKey(shared, hex(CLIENT_PUB), hex(DAEMON_PUB)))
    }

    @Test fun opensWhatGoSealed() {
        val got = open(privateKey(DAEMON_PRIV), hex(DAEMON_PUB), SESSION, APPROVAL, hex(GO_SEALED))
        assertEquals(SECRET, String(got, Charsets.UTF_8))
    }

    @Test fun sealsWithAFreshKeyAndNonceEachTime() {
        val a = SecretSeal.seal(hex(DAEMON_PUB), SESSION, APPROVAL, SECRET.toByteArray())
        val b = SecretSeal.seal(hex(DAEMON_PUB), SESSION, APPROVAL, SECRET.toByteArray())
        assertEquals(SecretSeal.PUB_LEN + SecretSeal.NONCE_LEN + SECRET.toByteArray().size + SecretSeal.TAG_LEN, a.size)
        assertEquals(4.toByte(), a[0])
        assertNotEquals(a.toList(), b.toList())
        assertFalse(String(a, Charsets.ISO_8859_1).contains("hunter2"))
        val daemon = privateKey(DAEMON_PRIV)
        assertEquals(SECRET, String(open(daemon, hex(DAEMON_PUB), SESSION, APPROVAL, a), Charsets.UTF_8))
        assertEquals(SECRET, String(open(daemon, hex(DAEMON_PUB), SESSION, APPROVAL, b), Charsets.UTF_8))
    }

    @Test fun boundToItsSessionAndApproval() {
        val sealed = SecretSeal.seal(hex(DAEMON_PUB), SESSION, APPROVAL, SECRET.toByteArray())
        val daemon = privateKey(DAEMON_PRIV)
        for ((session, approval) in listOf(SESSION to "ap_2", "other" to APPROVAL, "$SESSION\u0000ap" to "_1")) {
            assertThrows(AEADBadTagException::class.java) { open(daemon, hex(DAEMON_PUB), session, approval, sealed) }
        }
        val altered = sealed.copyOf().also { it[it.size - 1] = (it[it.size - 1].toInt() xor 1).toByte() }
        assertThrows(AEADBadTagException::class.java) { open(daemon, hex(DAEMON_PUB), SESSION, APPROVAL, altered) }
    }

    @Test fun refusesKeysThatAreNotPointsAndSecretsOutOfBounds() {
        val pub = hex(DAEMON_PUB)
        val notOnCurve = pub.copyOf().also { it[64] = (it[64].toInt() xor 1).toByte() }
        val compressed = byteArrayOf(2) + pub.copyOfRange(1, 33)
        val short = pub.copyOf(64)
        for (bad in listOf(notOnCurve, compressed, short, ByteArray(65))) {
            assertThrows(IllegalArgumentException::class.java) { SecretSeal.seal(bad, SESSION, APPROVAL, byteArrayOf(1)) }
        }
        assertThrows(IllegalArgumentException::class.java) { SecretSeal.seal(pub, SESSION, APPROVAL, ByteArray(0)) }
        assertThrows(IllegalArgumentException::class.java) { SecretSeal.seal(pub, SESSION, APPROVAL, ByteArray(SecretSeal.MAX_SECRET + 1)) }
        assertTrue(SecretSeal.seal(pub, SESSION, APPROVAL, ByteArray(SecretSeal.MAX_SECRET) { 'x'.code.toByte() }).isNotEmpty())
    }

    @Test fun encodesPointsAtFullWidth() {
        val pub = hex(CLIENT_PUB)
        assertArrayEquals(pub, SecretSeal.encodePoint((SecretSeal.decodePoint(pub) as java.security.interfaces.ECPublicKey).w))
    }

    private companion object {
        const val SESSION = "893434dbda012e19"
        const val APPROVAL = "ap_1"
        const val SECRET = "hunter2 \$HOME\n비밀"
        const val DAEMON_PRIV = "525ef48dac33f1de83351774968054ab38d221c526bd46ac30fa02f576b53c5c"
        const val DAEMON_PUB = "0443528e1dccc5cb8c0c90cf2704f145b24e3aef6581754bb0575657f196d1886bff7c9bef65ca96d3483cf864b893f5cabc6a07b1b9c92b1f51d3073508f7a15f"
        const val CLIENT_PRIV = "728bb4bc662c5968ee5ba76808482263d784942c1931df4fb177dec752187f26"
        const val CLIENT_PUB = "04d95aeb78007f47ecf3e8d620ff0790a6ac3b96b1233195cc023efe01c4d7754c5282adaf5eed31d4d0b47f83bd4e432d1383a46370b23acf515925c8e7fa14b3"
        const val SHARED = "16a32a2457bb102d759187f1719a43d3b63dd8030c52b87d2a28e92cc8209e0b"
        const val KEY = "d645a5ce5e30a78f6417d036a5358726813c92382d5365080a7923f86885f5b1"
        const val SEALED = CLIENT_PUB +
            "6d616b6f2d6e6f6e63653132" +
            "024d89196d633e4bfeb9986e4a5696f1d19113f6216b0c8a4747096037a73b5f5f44a56d"

        /** Sealed by Go's secretseal.Seal, with a key and nonce of its own. */
        const val GO_SEALED = "04762ebfd99726aa328cadaa8bbf41797955129ee49f65acb487df2eeb57c969a31656b41604b426e80fca12248c3bb72ddc0c26d0d04b9c33f4ca97b3b4a52369b84103c15e306f0197b534dc05229a9f3450aa60ce75bf8f90f9c5296383829c750ecabea257caabd964910280306ad9"
    }
}
