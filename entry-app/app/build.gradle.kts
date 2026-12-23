import java.util.Properties
import javax.inject.Inject
import org.gradle.process.ExecOperations

plugins {
    id("com.android.application")
}

// Release signing is read from an external properties file (never committed):
// DROIDMUX_SIGNING_PROPERTIES or entry-app/signing.properties with keys
// storeFile, storePassword, keyAlias, keyPassword.
val signingProps = Properties()
val signingPropsPath = System.getenv("DROIDMUX_SIGNING_PROPERTIES")
    ?: rootProject.file("signing.properties").takeIf { it.exists() }?.absolutePath
if (signingPropsPath != null) {
    File(signingPropsPath).inputStream().use { signingProps.load(it) }
}
val releaseSigningReady = listOf("storeFile", "storePassword", "keyAlias", "keyPassword")
    .all { !signingProps.getProperty(it).isNullOrBlank() }

android {
    namespace = "com.droidmux.entry"
    compileSdk = 37
    compileSdkMinor = 2

    defaultConfig {
        applicationId = "com.droidmux.entry"
        minSdk = 30
        targetSdk = 37
        versionCode = 1
        versionName = System.getenv("DROIDMUX_VERSION") ?: "0.1.0"
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    signingConfigs {
        if (releaseSigningReady) {
            create("release") {
                storeFile = File(signingProps.getProperty("storeFile"))
                storePassword = signingProps.getProperty("storePassword")
                keyAlias = signingProps.getProperty("keyAlias")
                keyPassword = signingProps.getProperty("keyPassword")
            }
        }
    }

    buildTypes {
        release {
            if (releaseSigningReady) {
                signingConfig = signingConfigs.getByName("release")
            }
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro",
            )
        }
    }

    packaging {
        resources {
            excludes += setOf(
                "META-INF/LICENSE.md",
                "META-INF/LICENSE.txt",
                "META-INF/NOTICE.md",
                "META-INF/NOTICE.txt",
                "META-INF/DEPENDENCIES",
            )
        }
    }
}

dependencies {
    implementation("com.flyfishxu:kadb:2.1.5")
    implementation("com.flyfishxu:kadb-mdns:2.1.4")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-core:1.11.0")
    testImplementation("junit:junit:4.13.2")
}

// 构建时把 arm64 agent 二进制放进 APK assets，避免仓库保存大体积预编译产物。
abstract class BuildAgentAsset : DefaultTask() {
    @get:InputDirectory
    abstract val agentDir: DirectoryProperty

    @get:InputDirectory
    abstract val protocolDir: DirectoryProperty

    @get:InputFiles
    abstract val moduleFiles: ConfigurableFileCollection

    @get:OutputDirectory
    abstract val outputDir: DirectoryProperty

    @get:Inject
    abstract val execOps: ExecOperations

    @TaskAction
    fun build() {
        val out = outputDir.get().asFile
        out.mkdirs()
        val outFile = File(out, "droidmux-agent")
        val repoRoot = agentDir.get().asFile.parentFile
        execOps.exec {
            workingDir(repoRoot)
            environment("CGO_ENABLED", "0")
            environment("GOOS", "linux")
            environment("GOARCH", "arm64")
            commandLine(
                "go", "build", "-trimpath", "-buildvcs=false",
                "-ldflags=-s -w -buildid=",
                "-o", outFile.absolutePath,
                "./agent/cmd/agent",
            )
        }
    }
}

val repoRootDir = rootProject.projectDir.parentFile
val buildAgentAsset = tasks.register<BuildAgentAsset>("buildAgentAsset") {
    agentDir.set(repoRootDir.resolve("agent"))
    protocolDir.set(repoRootDir.resolve("protocol"))
    moduleFiles.from(repoRootDir.resolve("go.mod"), repoRootDir.resolve("go.sum"))
    outputDir.set(layout.buildDirectory.dir("generated/assets"))
}

androidComponents {
    onVariants { variant ->
        variant.sources.assets?.addGeneratedSourceDirectory(buildAgentAsset, BuildAgentAsset::outputDir)
    }
}
