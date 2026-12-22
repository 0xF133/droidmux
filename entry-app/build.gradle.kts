buildscript {
    repositories {
        mavenCentral()
    }
    dependencies {
        // Kadb 2.1.5 由 Kotlin 2.4.20 编译；AGP 9.4.1 默认 KGP 2.2.10 读不了其 metadata。
        classpath("org.jetbrains.kotlin:kotlin-gradle-plugin:2.4.20")
    }
}

plugins {
    id("com.android.application") version "9.4.1" apply false
}
