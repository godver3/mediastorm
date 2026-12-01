# Contributing

The root repository contains the Go backend, documentation, and deployment tooling. The native clients are separate repositories with their own build instructions.

```bash
# Backend
cd backend
make run
make test
make check
make build

# Web client (served by the backend at /watch from web/dist)
cd web
npm ci
npm run dev        # http://localhost:5180/watch/, proxies /api to the backend on :7777
npm run typecheck && npm run lint && npm run test
npm run build      # -> web/dist; reload /watch on the backend, no restart needed

# Full local stack, from the repository root
./dev.sh start
./dev.sh restart backend
./dev.sh stop
```

`STRMR_WEB_APP_DIR` points the backend at another web client build (the image sets it to `/opt/strmr-web`).

The main backend layout is:

- `backend/handlers/` — HTTP and web handlers
- `backend/services/` — business logic and integrations
- `backend/internal/` — core infrastructure and datastore packages
- `web/` — the browser client (Vite, React, TanStack Router and Query, Tailwind)

Native clients:

- [mediastorm-native-apple](https://github.com/godver3/mediastorm-native-apple) — iOS and tvOS (SwiftUI). Requires Xcode and [XcodeGen](https://github.com/yonaskolb/XcodeGen): `xcodegen generate`, then open `StrmrTV.xcodeproj`.
- [mediastorm-native-android](https://github.com/godver3/mediastorm-native-android) — Android and Android TV (Jetpack Compose). Requires JDK 17 and the Android SDK: `./gradlew :mobile:assembleDebug` (phone and tablet) or `./gradlew :app:assembleDebug` (Android TV).
