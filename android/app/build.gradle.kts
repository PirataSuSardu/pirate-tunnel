import java.util.Properties

plugins {
    id("com.android.application")
}

// Release signing: put keystore.properties (storeFile, storePassword, keyAlias, keyPassword)
// next to settings.gradle.kts. It is git-ignored. Without it the release build is unsigned.
// Version comes from the panel source so app and panel always match.
val panelVersion = Regex("const version = \"(.+)\"")
    .find(rootProject.file("../server/main.go").readText())!!.groupValues[1]
val panelVersionCode = panelVersion.split(".").map { it.toInt() }.let { it[0] * 10000 + it[1] * 100 + it[2] }

val keystoreProps = Properties().apply {
    val f = rootProject.file("keystore.properties")
    if (f.exists()) f.inputStream().use { load(it) }
}

android {
    namespace = "com.piratetunnel.app"
    compileSdk = 36

    defaultConfig {
        applicationId = "com.piratetunnel.app"
        minSdk = 26
        targetSdk = 36
        versionCode = panelVersionCode
        versionName = panelVersion
        ndk { abiFilters += listOf("arm64-v8a", "armeabi-v7a", "x86_64") }
    }

    signingConfigs {
        if (keystoreProps.getProperty("storeFile") != null) {
            create("release") {
                storeFile = rootProject.file(keystoreProps.getProperty("storeFile"))
                storePassword = keystoreProps.getProperty("storePassword")
                keyAlias = keystoreProps.getProperty("keyAlias")
                keyPassword = keystoreProps.getProperty("keyPassword")
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            signingConfigs.findByName("release")?.let { signingConfig = it }
        }
    }

    // The panel is a Go executable shipped as lib/<abi>/libpiratetunnel.so so Android
    // installs it in the (executable) native library directory.
    packaging {
        jniLibs {
            useLegacyPackaging = true
            keepDebugSymbols += "**/libpiratetunnel.so"
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}
