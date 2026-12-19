package dev.ironpark.mako.net

import org.junit.Assert.*
import org.junit.Test

class AppUpdatesTest {
    @Test fun versionsCompareNumericallyAndRejectPrereleasesAndInvalidTags() {
        assertTrue(ReleaseVersion.parse("android-v0.10.0")!! > ReleaseVersion.parse("0.9.99")!!)
        assertEquals(ReleaseVersion.parse("v1.2.3"), ReleaseVersion.parse("1.2.3+build.7"))
        for (version in listOf("1.2", "1.2.3-rc1", "1.2.999999999999", "../1.2.3", "android-v1.2.3.apk")) assertNull(ReleaseVersion.parse(version))
        val release = AndroidRelease("1.2.3", "", "", "", "", 0, "", "")
        assertTrue(release.newerThan("1.2.2"))
        assertFalse(release.newerThan("1.2.3"))
        assertFalse(release.newerThan("1.3.0"))
    }

    @Test fun checksumsMustMatchTheExactAssetNameAndValidSha256() {
        val digest = sha256("hello".toByteArray())
        assertEquals("2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", digest)
        assertEquals(digest, checksumFor("mako.apk", "$digest  other.apk\n${digest.uppercase()} *mako.apk\n"))
        assertNull(checksumFor("mako.apk", "$digest  another-mako.apk"))
        assertNull(checksumFor("mako.apk", "bad-checksum  mako.apk"))
    }

    @Test fun unifiedAndLegacyReleaseSelectionChecksAndroidAsset() {
        val sha = "a".repeat(64)
        val json = """
            [
              {"tag_name":"v50.0.0","draft":false,"prerelease":false,"html_url":"https://github.com/ironpark/mako/releases/tag/v50.0.0","body":"","assets":[{"name":"mako-50.0.0-macos-arm64.dmg","size":100,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v50.0.0/mako-50.0.0-macos-arm64.dmg","digest":"sha256:$sha"}]},
              {"tag_name":"android-v0.9.0","draft":false,"prerelease":false,"html_url":"https://github.com/ironpark/mako/releases/tag/android-v0.9.0","body":"","assets":[{"name":"mako-android-v0.9.0.apk","size":100,"browser_download_url":"https://github.com/ironpark/mako/releases/download/android-v0.9.0/mako-android-v0.9.0.apk","digest":"sha256:$sha"}]},
              {"tag_name":"v0.10.0","draft":false,"prerelease":false,"html_url":"https://github.com/ironpark/mako/releases/tag/v0.10.0","body":"notes","assets":[{"name":"mako-0.10.0-android.apk","size":200,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v0.10.0/mako-0.10.0-android.apk","digest":"sha256:$sha"},{"name":"SHA256SUMS","size":64,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v0.10.0/SHA256SUMS"}]},
              {"tag_name":"v9.0.0","draft":false,"prerelease":true,"html_url":"https://github.com/ironpark/mako/releases/tag/v9.0.0","body":"","assets":[{"name":"mako-9.0.0-android.apk","size":100,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v9.0.0/mako-9.0.0-android.apk","digest":"sha256:$sha"}]}
            ]
        """.trimIndent()
        val selected = latestAndroidRelease(json)
        assertNotNull(selected)
        assertEquals("0.10.0", selected!!.version)
        assertEquals("mako-0.10.0-android.apk", selected.apkName)
        assertEquals("https://github.com/ironpark/mako/releases/download/v0.10.0/SHA256SUMS", selected.sumsUrl)
    }

    @Test fun singleLatestReleaseObjectSelectionChecksAndroidAsset() {
        val sha = "b".repeat(64)
        val withApk = """
            {"tag_name":"v0.31.1","draft":false,"prerelease":false,"html_url":"https://github.com/ironpark/mako/releases/tag/v0.31.1","body":"notes","assets":[{"name":"mako-0.31.1-android.apk","size":300,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v0.31.1/mako-0.31.1-android.apk","digest":"sha256:$sha"},{"name":"SHA256SUMS","size":64,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v0.31.1/SHA256SUMS"}]}
        """.trimIndent()
        val parsed = androidRelease(withApk)
        assertNotNull(parsed)
        assertEquals("0.31.1", parsed!!.version)
        assertEquals("mako-0.31.1-android.apk", parsed.apkName)
        assertEquals("https://github.com/ironpark/mako/releases/download/v0.31.1/SHA256SUMS", parsed.sumsUrl)

        val desktopOnly = """
            {"tag_name":"v0.31.2","draft":false,"prerelease":false,"html_url":"https://github.com/ironpark/mako/releases/tag/v0.31.2","body":"","assets":[{"name":"mako-0.31.2-macos-arm64.dmg","size":100,"browser_download_url":"https://github.com/ironpark/mako/releases/download/v0.31.2/mako-0.31.2-macos-arm64.dmg","digest":"sha256:$sha"}]}
        """.trimIndent()
        assertNull(androidRelease(desktopOnly))
    }
}
