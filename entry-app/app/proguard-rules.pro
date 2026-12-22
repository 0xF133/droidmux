# Keep Kadb/BouncyCastle/SPAKE2/HiddenApiBypass: pairing and JCA providers use
# reflection and service lookups that R8 cannot trace statically.
-keepattributes *Annotation*,Signature,InnerClasses,EnclosingMethod

-keep class com.flyfishxu.kadb.** { *; }
-keep class com.flyfish233.crypto.** { *; }
-keep class org.lsposed.hiddenapibypass.** { *; }
-keep class org.bouncycastle.** { *; }
-dontwarn org.bouncycastle.**
-dontwarn com.flyfishxu.kadb.**
-dontwarn com.flyfish233.crypto.**
