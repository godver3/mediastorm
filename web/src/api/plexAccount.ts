/**
 * A profile's own Plex account (Plex bridge, backend handlers/plex_own_account.go): linked, the
 * profile appears as a Plex server in the user's Plex apps. The admin decides whether users may.
 */
import { apiRequest } from './client';

export interface PlexAccount {
  /** The admin allows linking. */
  available: boolean;
  linked: boolean;
  /** The Plex account's user name. */
  owner?: string;
  /** Waiting for the approval on this plex.tv page. */
  linkUrl?: string;
  /** The server's name in Plex apps. */
  server?: string;
  running?: boolean;
  /** plex.tv lists the server. */
  listed?: boolean;
  /** plex.tv reaches it right now. */
  present?: boolean;
  /** Until when the server's certificate is valid; without one there are no secure connections. */
  certificate?: string;
  error?: string;
}

const path = (profileId: string) => `/users/${encodeURIComponent(profileId)}/plex-account`;

export const plexAccountKey = (profileId: string) => ['plexAccount', profileId] as const;

export const getPlexAccount = (profileId: string, signal?: AbortSignal) =>
  apiRequest<PlexAccount>(path(profileId), { signal });

/** Starts linking; the answer names the plex.tv page where the user approves it. */
export const linkPlexAccount = (profileId: string) =>
  apiRequest<{ url: string }>(`${path(profileId)}/link`, { method: 'POST' });

export const unlinkPlexAccount = (profileId: string) =>
  apiRequest<PlexAccount>(path(profileId), { method: 'DELETE' });

/** The setting shows where linking is possible, and where a link exists that can be removed. */
export const showsPlexAccount = (a?: PlexAccount) => !!a && (a.available || a.linked);
