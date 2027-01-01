# Frontend Local Development Guide

Guide for developing the React web UI locally.

## Quick Start

```bash
cd packages/web
npm install
npm run dev
```

The web UI will be available at <http://localhost:3000>.

## Development Modes

### Demo Mode (Unauthenticated)

When not signed in, the app displays **generated demo data**:

- Realistic activity patterns created client-side
- No backend services required
- Perfect for UI development and testing

Just run `npm run dev` and start developing.

### Authenticated Mode (Local Emulators)

For fully offline authenticated development using Firebase Emulators:

1. **Start backend services**:

   ```bash
   just start-frontend  # Starts Firebase Emulators + API Gateway + PostgreSQL
   ```

2. **Start frontend dev server**:

   ```bash
   cd packages/web && npm run dev
   ```

   `.env.development` turns the emulators on (`VITE_USE_FIREBASE_EMULATORS=true`) and
   points the Firebase config at their project, `desirelines-local`, so no
   `.env.development.local` is needed for this mode.

Console should show:

```
🔐 Auth emulator connected: 127.0.0.1:9099
🔥 Firestore emulator connected: 127.0.0.1:8089
```

The Firebase Emulator UI is available at <http://localhost:4000> for managing test users.

**Note:** Emulator data is in-memory only and resets when stopped.

### Use Deployed Dev API

For simplest setup, point to the deployed dev API via Firebase Hosting:

```bash
# In packages/web/.env.development.local:
VITE_API_GATEWAY_URL=https://desirelines-dev.web.app/api
```

No local backend setup needed.

## Environment Configuration

`packages/web/.env.development` holds the defaults for the emulator mode above.
To override them, create `packages/web/.env.development.local` (gitignored):

```bash
# Use a real Firebase project instead of the emulators
VITE_USE_FIREBASE_EMULATORS=false
VITE_FIREBASE_API_KEY=your-api-key
VITE_FIREBASE_AUTH_DOMAIN=your-project.firebaseapp.com
VITE_FIREBASE_PROJECT_ID=your-project-id

# Set to true only if that project's Firebase email provider is on
VITE_EMAIL_SIGN_IN=false

# Optional: Override API Gateway URL (defaults to http://localhost:8084/api)
VITE_API_GATEWAY_URL=http://localhost:8084/api
```

With the emulators off, the app refuses to start on the emulator project and says
which values to set. Any invalid configuration shows a "Configuration Error" page
naming the variables at fault.

## Service URLs

| Service | URL | Notes |
|---------|-----|-------|
| Web UI | <http://localhost:3000> | Vite dev server |
| API Gateway | <http://localhost:8084/api> | When running locally |
| Firebase Emulator UI | <http://localhost:4000> | Manage test users |
| Auth Emulator | localhost:9099 | When emulators enabled |
| Firestore Emulator | localhost:8089 | When emulators enabled |

## Common Commands

```bash
# Start dev server
npm run dev

# Type checking
npm run typecheck

# Linting (oxlint, including type-aware rules); lint:fix applies safe fixes
npm run lint

# Unused files, exports and dependencies (knip; CI fails on any)
npm run knip

# Run tests
npm test

# Run tests with UI
npm run test:ui
```

Linting is configured in `packages/web/.oxlintrc.json`. For in-editor diagnostics, install
the Oxc extension (`oxc.oxc-vscode` for VS Code), which runs the project's own oxlint and
picks up the type-aware setting from that file; the ESLint extension no longer applies.
Inline `eslint-disable` comments still work, and oxlint warns when one no longer
suppresses anything.

## Development Workflow

### UI Changes

- Edit files in `packages/web/src/`
- Hot reload picks up changes automatically
- No restart needed

### Testing Auth Flows

- Use demo mode for UI development (no sign-in, client-side generated data)
- Use Firebase Emulators for authenticated local testing — click "Sign in with Strava" in the account menu to sign in instantly (mock Strava adapter skips the real OAuth redirect)
- The full auth middleware runs locally, verifying real Firebase JWTs against the emulator
- For end-to-end OAuth testing against real Strava, use a tunnel (ngrok/cloudflared) or the deployed dev API

## Troubleshooting

### Port Already in Use

The dev server stops if port 3000 is taken. It doesn't move to another port, because
sign-in returns to port 3000. Free the port first:

```bash
lsof -i :3000
kill <PID>
```

### Dependencies Issues

```bash
cd packages/web
rm -rf node_modules package-lock.json
npm install
```

### Firestore Permission Errors

- Check if emulators are running: `docker ps | grep firebase`
- Verify `VITE_USE_FIREBASE_EMULATORS=true` is set
- Restart dev server after changing env vars

### Auth Emulator Issues

- Verify `FIREBASE_AUTH_EMULATOR_HOST` is set in API Gateway logs
- Check Emulator UI at <http://localhost:4000> for test users
