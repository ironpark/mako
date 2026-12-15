pluginManagement {
    repositories {
        google()
        // Mirror Maven Central via Google Cloud Storage first to avoid HTTP 429
        // rate limits on shared CI runner IPs; falls through to mavenCentral() on 404.
        maven("https://maven-central.storage-download.googleapis.com/maven2/")
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google()
        maven("https://maven-central.storage-download.googleapis.com/maven2/")
        mavenCentral()
        // Termux's terminal emulator, which draws an attached session.
        maven("https://jitpack.io") {
            content { includeGroup("com.github.termux.termux-app") }
        }
    }
}

rootProject.name = "mako"
include(":app")
