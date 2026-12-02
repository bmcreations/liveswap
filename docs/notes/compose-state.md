# Keeping Compose state on Android

The runtime used to recompose with `HotReloaderKt.simulateHotReload`, which disposes the
composition. Only `rememberSaveable` state survived, so a sent message in the [porchlight](https://github.com/bmcreations/porchlight) sample app, held in a
plain `remember`, was gone after the first apply.

Now `android/builder/groupkeys.py` reads the `startRestartGroup` keys out of each changed class
with `javap`, comparing it to the baseline or the last patched copy, and the runtime calls
`HotReloaderKt.invalidateGroupsWithKey` for those keys only. Those groups run again with the new
code and keep their remembered values. With no keys the runtime falls back to
`simulateHotReload`. A change to a class initializer (a top-level or companion `val`, an object's
fields) is refused with exit 3, because that code runs only when the class loads; see "[Rebuild
fallback](../reference.md#rebuild-fallback)". Only a class that already had an initializer is checked: a file's first top-level
`val` adds one, and the builder lets it through as a patch, with no fallback. `RedefineClasses`
can't add a method, so the app is likely to reject it with 409 `needsRebuild`, but that case
hasn't been run.

On that [API 36 emulator](../reference.md#launch-through-loupe) five demo edits and six edge cases kept the sent message. An edit inside
the composable that owns the `remember` still resets it, since that group is the one that runs
again.
