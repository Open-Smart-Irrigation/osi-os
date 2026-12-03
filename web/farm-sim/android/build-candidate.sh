#!/usr/bin/env bash
# Package the already built dist. Each candidate gets a throwaway local signature.
set -euo pipefail
out=$(realpath -m "${1:?usage: build-candidate.sh OUTPUT.apk}")
root=$(cd "$(dirname "$0")/.." && pwd)
test ! -e "$out"
tools=${ANDROID_BUILD_TOOLS:?set ANDROID_BUILD_TOOLS to an SDK build-tools directory}
platform=${ANDROID_PLATFORM_JAR:?set ANDROID_PLATFORM_JAR to android-35/android.jar}
scratch=$(mktemp -d "$(dirname "$out")/android-pack.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
mkdir -p "$scratch"/{classes,dex,assets/site}
cp -a "$root/dist/." "$scratch/assets/site/"
test -s "$scratch/assets/site/phone/phone.html"
javac -source 8 -target 8 -encoding UTF-8 -bootclasspath "$platform:$tools/core-lambda-stubs.jar" \
  -d "$scratch/classes" "$root/android/java/FarmActivity.java"
mapfile -d '' classes < <(find "$scratch/classes" -name '*.class' -print0)
"$tools/d8" --lib "$platform" --min-api 28 --output "$scratch/dex" "${classes[@]}"
"$tools/aapt2" compile --dir "$root/android/res" -o "$scratch/resources.zip"
"$tools/aapt2" link -I "$platform" --manifest "$root/android/AndroidManifest.xml" \
  -A "$scratch/assets" -o "$scratch/raw.apk" "$scratch/resources.zip"
(cd "$scratch/dex" && zip -q "$scratch/raw.apk" classes.dex)
"$tools/zipalign" -f 4 "$scratch/raw.apk" "$scratch/aligned.apk"
(umask 077
 openssl rand -hex 24 > "$scratch/pass"
 keytool -genkeypair -alias local -keyalg RSA -keysize 2048 -validity 3650 -storetype PKCS12 \
   -keystore "$scratch/candidate.p12" -storepass:file "$scratch/pass" -dname 'CN=Farm Sim Local Candidate')
"$tools/apksigner" sign --ks "$scratch/candidate.p12" --ks-pass "file:$scratch/pass" \
  --out "$scratch/signed.apk" "$scratch/aligned.apk"
"$tools/apksigner" verify "$scratch/signed.apk"
mv "$scratch/signed.apk" "$out"
