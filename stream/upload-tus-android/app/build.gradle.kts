plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.plugin.compose")
}

android {
    namespace = "net.bunny.examples.upload"
    compileSdk {
        version = release(37) { minorApiLevel = 2 }
    }

    defaultConfig {
        applicationId = "net.bunny.examples.upload"
        minSdk = 26
        targetSdk = 37
        versionCode = 1
        versionName = "1.0"

        // The signing server from server.mjs. The emulator reaches your computer at 10.0.2.2.
        // On a real phone, use your computer's IP address and add it to network_security_config.xml.
        buildConfigField("String", "SIGNING_SERVER_URL", "\"http://10.0.2.2:3000\"")
    }

    buildFeatures {
        compose = true
        buildConfig = true
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

dependencies {
    implementation(platform("androidx.compose:compose-bom:2026.11.01"))
    implementation("androidx.compose.material3:material3")
    implementation("androidx.core:core-ktx:1.19.1")
    implementation("androidx.activity:activity-compose:1.13.0")
    implementation("androidx.lifecycle:lifecycle-viewmodel-compose:2.11.1")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.11.0")

    implementation("io.tus.java.client:tus-java-client:0.5.1")
    implementation("io.tus.android.client:tus-android-client:0.1.12")
}
