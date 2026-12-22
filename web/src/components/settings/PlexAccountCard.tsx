import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';
import {
  getPlexAccount,
  linkPlexAccount,
  plexAccountKey,
  showsPlexAccount,
  unlinkPlexAccount,
  type PlexAccount,
} from '@/api/plexAccount';
import { Button } from '@/components/Button';
import { errorMessage } from '@/components/EmptyState';
import { SettingRow, SettingsCard } from './SettingsControls';

function stateText(a: PlexAccount): string {
  if (!a.available) return 'Turned off by the admin for now. The link is kept.';
  if (!a.running) return 'The server for this profile is not running right now.';
  if (!a.listed) return 'plex.tv does not list the server yet; this can take a minute.';
  const how = `Sign in to a Plex app with this account and choose the server “${a.server}”.`;
  if (a.certificate) return how;
  return `${how} Plex in the browser cannot connect yet: the certificate from plex.tv is missing. It comes by itself, after linking again up to a day later.`;
}

/** Links the profile with the user's own Plex account; hidden where the admin does not allow it. */
export function PlexAccountCard({ profileId }: { profileId: string }) {
  const queryClient = useQueryClient();
  const key = plexAccountKey(profileId);
  const query = useQuery({
    queryKey: key,
    queryFn: ({ signal }) => getPlexAccount(profileId, signal),
    retry: false, // servers without the feature
    // The approval happens on plex.tv, the listing a moment later.
    refetchInterval: (q) => {
      const a = q.state.data;
      if (a?.linkUrl || (a?.linked && a.running && !a.listed)) return 3000;
      return a?.linked && a.running && !a.certificate ? 30000 : false;
    },
  });
  const [confirming, setConfirming] = useState(false);
  const link = useMutation({
    mutationFn: async () => {
      // Opened before the request: browsers block windows opened later.
      const win = window.open('', '_blank');
      try {
        const { url } = await linkPlexAccount(profileId);
        if (win) {
          win.opener = null;
          win.location.href = url;
        }
      } catch (err) {
        win?.close();
        throw err;
      }
    },
    onSettled: () => queryClient.invalidateQueries({ queryKey: key }),
  });
  const unlink = useMutation({
    mutationFn: () => unlinkPlexAccount(profileId),
    onSuccess: (a) => queryClient.setQueryData(key, a),
    onSettled: () => setConfirming(false),
  });

  // Only the last attempt's error is shown.
  const startLink = () => {
    unlink.reset();
    link.mutate();
  };
  const startUnlink = () => {
    link.reset();
    unlink.mutate();
  };

  const a = query.data;
  if (!a || !showsPlexAccount(a)) return null;
  const failed = link.error ?? unlink.error;
  return (
    <SettingsCard
      title="Plex apps"
      description="Link your own Plex account to watch with this profile in Plex apps. You sign in at plex.tv; mediastorm never sees your password. plex.tv learns the profile’s name and the server’s address."
    >
      {a.linked ? (
        <SettingRow
          label={`Linked with ${a.owner || 'your Plex account'}`}
          description={stateText(a)}
        >
          {confirming ? (
            <div className="flex gap-2">
              <Button variant="danger" onClick={startUnlink} loading={unlink.isPending}>
                Unlink now
              </Button>
              <Button variant="secondary" onClick={() => setConfirming(false)}>
                Cancel
              </Button>
            </div>
          ) : (
            <Button variant="secondary" onClick={() => setConfirming(true)}>
              Unlink
            </Button>
          )}
        </SettingRow>
      ) : a.linkUrl ? (
        <SettingRow
          label="Waiting for your approval"
          description={
            <>
              Approve the link on{' '}
              <a href={a.linkUrl} target="_blank" rel="noopener noreferrer" className="underline">
                plex.tv
              </a>
              , signed in with the account you want to link.
            </>
          }
        >
          <Button variant="secondary" onClick={startUnlink} loading={unlink.isPending}>
            Cancel
          </Button>
        </SettingRow>
      ) : (
        <SettingRow
          label="Not linked"
          description="Only you see the server; people you share it with and your Plex Home do not get in."
        >
          <Button onClick={startLink} loading={link.isPending}>
            Link Plex account
          </Button>
        </SettingRow>
      )}
      {failed || a.error ? (
        <p role="alert" className="px-5 py-3 text-sm text-danger">
          {failed ? errorMessage(failed) : a.error}
        </p>
      ) : null}
    </SettingsCard>
  );
}
