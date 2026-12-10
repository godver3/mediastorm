import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { RulesPanel } from './RulesPanel';

const json = (body: unknown) =>
  new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } });

function serve(
  rule: Record<string, unknown> = { keep: { mode: 'latest', n: 5 } },
  defaultKeep: unknown | (() => unknown) = { mode: 'all', n: 0 },
) {
  const puts: unknown[] = [];
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
    const url = String(input);
    if (init?.method === 'PUT') {
      puts.push(JSON.parse(String(init.body)));
      return json({});
    }
    if (url.includes('/live/recording-rules'))
      return json({
        rules: [
          {
            id: 'rule1',
            matchType: 'title',
            pattern: 'Doctor Who',
            channelName: 'BBC One',
            enabled: true,
            ...rule,
          },
        ],
      });
    if (url.includes('/live/recording-storage'))
      return json({
        usedBytes: 12_000_000_000,
        profileUsedBytes: 2_000_000_000,
        freeBytes: 80_000_000_000,
        freeKnown: true,
        maxBytes: 0,
        minFreeBytes: 0,
        shortfallBytes: 4_000_000_000,
        defaultKeep: typeof defaultKeep === 'function' ? defaultKeep() : defaultKeep,
      });
    return json({ paddingBeforeSeconds: 0, paddingAfterSeconds: 0 });
  });
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <RulesPanel profileId="p1" onNotice={() => {}} />
    </QueryClientProvider>,
  );
  return puts;
}

afterEach(() => vi.restoreAllMocks());

describe('RulesPanel retention', () => {
  it('shows the rule keep and storage', async () => {
    serve();
    expect(await screen.findByText(/Keeps the latest 5/)).toBeInTheDocument();
    expect(await screen.findByText('12.0 GB used · 80.0 GB free')).toBeInTheDocument();
    expect(await screen.findByText('Yours: 2.0 GB')).toBeInTheDocument();
    expect(screen.getByRole('status')).toHaveTextContent(
      '4.0 GB over the storage limits, and no other recording may be deleted for space.',
    );
  });

  it('warns before a stricter keep and sends it', async () => {
    const puts = serve();
    await userEvent.click(await screen.findByRole('button', { name: 'Edit Doctor Who' }));
    const count = screen.getByLabelText('Recordings') as HTMLInputElement;
    expect(count.value).toBe('5');
    expect(screen.queryByRole('alert')).toBeNull();
    await userEvent.clear(count);
    await userEvent.type(count, '3');
    expect(screen.getByRole('alert')).toHaveTextContent(/deleted soon after you save/);
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toMatchObject({ profileId: 'p1', keep: { mode: 'latest', n: 3 } });
  });

  it('leaves the keep alone when only padding changes', async () => {
    const puts = serve();
    await userEvent.click(await screen.findByRole('button', { name: 'Edit Doctor Who' }));
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'all');
    expect(screen.queryByRole('alert')).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'latest');
    expect((screen.getByLabelText('Recordings') as HTMLInputElement).value).toBe('5');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).not.toHaveProperty('keep');
  });
});

describe('RulesPanel server default keep', () => {
  it('shows a rule following the default and leaves it following it', async () => {
    const puts = serve(
      { keep: { mode: 'default' }, effectiveKeep: { mode: 'latest', n: 5 } },
      { mode: 'latest', n: 5 },
    );
    expect(await screen.findByText(/Keeps the latest 5 \(server default\)/)).toBeInTheDocument();
    expect(await screen.findByText('Server default keep: the latest 5')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Edit Doctor Who' }));
    const select = screen.getByLabelText('Keep') as HTMLSelectElement;
    expect(select.value).toBe('default');
    expect(
      screen.getByRole('option', { name: 'Server default (the latest 5)' }),
    ).toBeInTheDocument();
    expect(screen.queryByLabelText('Recordings')).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).not.toHaveProperty('keep');
  });

  it('warns when the default keeps less than the rule did', async () => {
    const puts = serve(
      { keep: { mode: 'all' }, effectiveKeep: { mode: 'all' } },
      { mode: 'latest', n: 3 },
    );
    await userEvent.click(await screen.findByRole('button', { name: 'Edit Doctor Who' }));
    await screen.findByRole('option', { name: 'Server default (the latest 3)' });
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'default');
    expect(screen.getByRole('alert')).toHaveTextContent(/deleted soon after you save/);
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toMatchObject({ keep: { mode: 'default', n: 0 } });
  });

  it('gives a rule a keep of its own', async () => {
    const puts = serve(
      { keep: { mode: 'default' }, effectiveKeep: { mode: 'latest', n: 5 } },
      { mode: 'latest', n: 5 },
    );
    await userEvent.click(await screen.findByRole('button', { name: 'Edit Doctor Who' }));
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'all');
    expect(screen.queryByRole('alert')).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'latest');
    expect((screen.getByLabelText('Recordings') as HTMLInputElement).value).toBe('5');
    // The same as the default: nothing more is deleted.
    expect(screen.queryByRole('alert')).toBeNull();
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toMatchObject({ keep: { mode: 'latest', n: 5 } });
  });
});

describe('RulesPanel server default read again', () => {
  it('shows a default changed meanwhile before saving it', async () => {
    let current = { mode: 'all', n: 0 };
    const puts = serve({ keep: { mode: 'all' }, effectiveKeep: { mode: 'all' } }, () => current);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit Doctor Who' }));
    await screen.findByRole('option', { name: 'Server default (all recordings)' });
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'default');
    expect(screen.queryByRole('alert')).toBeNull();
    // Meanwhile the administrator makes the default stricter.
    current = { mode: 'latest', n: 2 };
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(
      await screen.findByText('The server default is now the latest 2. Check and save again.'),
    ).toBeInTheDocument();
    expect(puts).toHaveLength(0);
    expect(
      screen.getByRole('option', { name: 'Server default (the latest 2)' }),
    ).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent(/deleted soon after you save/);
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toMatchObject({ keep: { mode: 'default', n: 0 } });
  });

  it('warns when the server does not say its default', async () => {
    const puts = serve({ keep: { mode: 'all' }, effectiveKeep: { mode: 'all' } }, null);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit Doctor Who' }));
    expect(screen.queryByText(/Server default keep:/)).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('Keep'), 'default');
    expect(screen.getByRole('option', { name: 'Server default' })).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent(/deleted soon after you save/);
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toMatchObject({ keep: { mode: 'default', n: 0 } });
  });
});
