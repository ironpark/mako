package dev.ironpark.mako.net

import java.math.BigInteger
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.PrivateKey
import java.security.PublicKey
import java.security.SecureRandom
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPublicKeySpec
import java.security.spec.ECFieldFp
import javax.crypto.Cipher
import javax.crypto.KeyAgreement
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

/**
 * SecretSeal seals a secret the user types for an agent to the daemon of
 * the session that asked for it (docs/protocol.md, Secrets), so that no
 * node relaying the answer reads it, as internal/secretseal does in Go:
 *
 *     client_pub (65 bytes, uncompressed P-256) || nonce (12) || AES-256-GCM ciphertext and tag (16)
 *
 * The key is HKDF-SHA256 of the ECDH shared secret, its X coordinate, with
 * no salt and info "mako secret v1" || client_pub || daemon_pub; the
 * additional data is session_id || 0x00 || approval_id. A one-time client
 * key is made for each answer. Only java.security and javax.crypto are
 * used.
 */
object SecretSeal {
    /** The length of an uncompressed P-256 public key. */
    const val PUB_LEN = 65

    /** The length of the AES-GCM nonce. */
    const val NONCE_LEN = 12

    /** The length of the AES-GCM tag. */
    const val TAG_LEN = 16

    /** The longest secret, in bytes, a daemon takes. */
    const val MAX_SECRET = 8 shl 10

    private const val FIELD_LEN = 32
    private val KDF_INFO = "mako secret v1".toByteArray(Charsets.US_ASCII)
    private val random = SecureRandom()

    /** P-256's parameters, as the platform's EC provider names them. */
    internal val p256: ECParameterSpec by lazy { (newKeyPair().public as ECPublicKey).params }

    /**
     * Seals secret to daemonPub, the request's Approval.secret_pub, for the
     * approval approvalId of session sessionId: what AnswerApproval.secret
     * carries. Throws [IllegalArgumentException] for a key that is not a
     * P-256 point, or a secret empty or longer than [MAX_SECRET].
     */
    fun seal(daemonPub: ByteArray, sessionId: String, approvalId: String, secret: ByteArray): ByteArray {
        val pair = newKeyPair()
        val nonce = ByteArray(NONCE_LEN).also { random.nextBytes(it) }
        return seal(daemonPub, sessionId, approvalId, secret, pair.private, encodePoint((pair.public as ECPublicKey).w), nonce)
    }

    /** Seals with the client key and nonce given, which tests fix. */
    internal fun seal(
        daemonPub: ByteArray, sessionId: String, approvalId: String, secret: ByteArray,
        clientPriv: PrivateKey, clientPub: ByteArray, nonce: ByteArray,
    ): ByteArray {
        require(secret.isNotEmpty()) { "the secret is empty" }
        require(secret.size <= MAX_SECRET) { "the secret is longer than ${MAX_SECRET} bytes" }
        require(clientPub.size == PUB_LEN && nonce.size == NONCE_LEN)
        val shared = agree(clientPriv, daemonPub)
        val key = deriveKey(shared, clientPub, daemonPub)
        shared.fill(0)
        try {
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.ENCRYPT_MODE, SecretKeySpec(key, "AES"), GCMParameterSpec(TAG_LEN * 8, nonce))
            cipher.updateAAD(aad(sessionId, approvalId))
            val sealed = cipher.doFinal(secret)
            val out = ByteArray(PUB_LEN + NONCE_LEN + sealed.size)
            clientPub.copyInto(out, 0)
            nonce.copyInto(out, PUB_LEN)
            sealed.copyInto(out, PUB_LEN + NONCE_LEN)
            return out
        } finally {
            key.fill(0)
        }
    }

    /** The ECDH shared secret of priv and the uncompressed point pub: its X coordinate, 32 bytes. */
    internal fun agree(priv: PrivateKey, pub: ByteArray): ByteArray {
        val ka = KeyAgreement.getInstance("ECDH")
        ka.init(priv)
        ka.doPhase(decodePoint(pub), true)
        val raw = ka.generateSecret()
        val fixed = fixedLength(raw)
        if (fixed !== raw) raw.fill(0)
        return fixed
    }

    /** HKDF-SHA256 (RFC 5869) of shared, with no salt, to the 32-byte AES key. */
    internal fun deriveKey(shared: ByteArray, clientPub: ByteArray, daemonPub: ByteArray): ByteArray {
        // No salt is a salt of HashLen zeros.
        val prk = hmac(ByteArray(FIELD_LEN), shared)
        val info = KDF_INFO + clientPub + daemonPub
        // One block of output is the 32 bytes wanted: T(1) = HMAC(PRK, info || 0x01).
        val okm = hmac(prk, info + byteArrayOf(1))
        prk.fill(0)
        return okm
    }

    internal fun aad(sessionId: String, approvalId: String): ByteArray =
        (sessionId + "\u0000" + approvalId).toByteArray(Charsets.UTF_8)

    /** The uncompressed encoding of a P-256 point: 0x04 || X || Y. */
    internal fun encodePoint(w: ECPoint): ByteArray {
        val out = ByteArray(PUB_LEN)
        out[0] = 4
        unsigned(w.affineX).copyInto(out, 1)
        unsigned(w.affineY).copyInto(out, 1 + FIELD_LEN)
        return out
    }

    /** The public key an uncompressed P-256 point encodes, checked to be on the curve. */
    internal fun decodePoint(pub: ByteArray): PublicKey {
        require(pub.size == PUB_LEN && pub[0] == 4.toByte()) { "not an uncompressed P-256 key" }
        val x = BigInteger(1, pub.copyOfRange(1, 1 + FIELD_LEN))
        val y = BigInteger(1, pub.copyOfRange(1 + FIELD_LEN, PUB_LEN))
        val curve = p256.curve
        val p = (curve.field as ECFieldFp).p
        require(x < p && y < p) { "not a P-256 point" }
        val lhs = y.multiply(y).mod(p)
        val rhs = x.multiply(x).multiply(x).add(curve.a.multiply(x)).add(curve.b).mod(p)
        require(lhs == rhs) { "not a P-256 point" }
        return KeyFactory.getInstance("EC").generatePublic(ECPublicKeySpec(ECPoint(x, y), p256))
    }

    private fun newKeyPair() = KeyPairGenerator.getInstance("EC").run {
        initialize(ECGenParameterSpec("secp256r1"), random)
        generateKeyPair()
    }

    private fun hmac(key: ByteArray, data: ByteArray): ByteArray {
        val mac = Mac.getInstance("HmacSHA256")
        mac.init(SecretKeySpec(key, "HmacSHA256"))
        return mac.doFinal(data)
    }

    /** n as FIELD_LEN unsigned big-endian bytes. */
    private fun unsigned(n: BigInteger): ByteArray = fixedLength(n.toByteArray())

    /** b, a big-endian number, as exactly FIELD_LEN bytes: a sign byte dropped, or zeros put before. */
    private fun fixedLength(b: ByteArray): ByteArray = when {
        b.size == FIELD_LEN -> b
        b.size > FIELD_LEN -> {
            require(b.take(b.size - FIELD_LEN).all { it == 0.toByte() }) { "a number longer than $FIELD_LEN bytes" }
            b.copyOfRange(b.size - FIELD_LEN, b.size)
        }
        else -> ByteArray(FIELD_LEN).also { b.copyInto(it, FIELD_LEN - b.size) }
    }
}
