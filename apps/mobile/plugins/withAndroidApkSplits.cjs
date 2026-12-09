const { withAppBuildGradle } = require("expo/config-plugins")

const apkSplits = `
    // Keep the published version code sequence for each ABI.
    splits {
        abi {
            reset()
            enable true
            universalApk true
            include "arm64-v8a", "x86_64"
        }
    }
    def abiVersionCodes = ["arm64-v8a": 2, "x86_64": 5]
    applicationVariants.all { variant ->
        variant.outputs.each { output ->
            def abi = output.getFilter(com.android.build.OutputFile.ABI)
            if (abiVersionCodes.containsKey(abi)) {
                output.versionCodeOverride = abiVersionCodes[abi] * 1000 + variant.versionCode
            }
        }
    }
`

module.exports = (config) => withAppBuildGradle(config, (mod) => {
  const { language, contents } = mod.modResults
  const anchor = "    signingConfigs {"
  if (language !== "groovy" || !contents.includes(anchor)) {
    throw new Error("Could not add APK splits to the Android app Gradle file")
  }
  if (!contents.includes(apkSplits)) {
    mod.modResults.contents = contents.replace(anchor, apkSplits + anchor)
  }
  return mod
})
