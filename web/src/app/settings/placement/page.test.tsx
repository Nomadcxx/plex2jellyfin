import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import PlacementSettingsPage from './page';

const getSettingsSection = vi.fn();
const putSettingsSection = vi.fn();
const getPlacementDrives = vi.fn();

vi.mock('@/lib/api/client', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api/client')>('@/lib/api/client');
  return {
    ...actual,
    getSettingsSection: (...args: unknown[]) => getSettingsSection(...args),
    putSettingsSection: (...args: unknown[]) => putSettingsSection(...args),
    getPlacementDrives: (...args: unknown[]) => getPlacementDrives(...args),
  };
});

const GiB = 1024 ** 3;

function driveFixture(mount: string, fill: number, extra: Record<string, unknown> = {}) {
  return {
    device: mount.length,
    mount,
    total_bytes: 1000 * GiB,
    free_bytes: (1000 - fill * 10) * GiB,
    fill_percent: fill,
    roots: [
      { path: `${mount}/MOVIES`, kind: 'movies' },
      { path: `${mount}/TVSHOWS`, kind: 'tv' },
    ],
    available: true,
    no_new_content: false,
    over_high_water: false,
    error: '',
    ...extra,
  };
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <PlacementSettingsPage />
    </QueryClientProvider>,
  );
}

describe('Placement settings', () => {
  beforeEach(() => {
    getSettingsSection.mockReset();
    putSettingsSection.mockReset();
    getPlacementDrives.mockReset();
    getSettingsSection.mockResolvedValue({ policy: 'even_fill', high_water_percent: 92, group_franchises: true, no_new_content: [] });
    putSettingsSection.mockResolvedValue({ saved: true, reload: { ok: true, reloaded: ['placement'] } });
    getPlacementDrives.mockResolvedValue({
      policy: 'even_fill',
      high_water_percent: 92,
      drives: [driveFixture('/mnt/S3', 48), driveFixture('/mnt/S8', 75), driveFixture('/mnt/S5', 95, { over_high_water: true })],
      next: {
        movie: { library: '/mnt/S3/MOVIES', reason: 'even_fill: /mnt/S3/MOVIES 48.0% -> 48.5% (2 eligible)' },
        movie_error: '',
        show: null,
        show_error: 'insufficient space across placement: /mnt/S5/TVSHOWS: over high-water 95.2% > 92%',
      },
    });
  });

  it('renders the three policies with even fill selected by default', async () => {
    renderPage();
    expect(await screen.findByRole('radio', { name: /even fill/i })).toBeChecked();
    expect(screen.getByRole('radio', { name: /most free space/i })).not.toBeChecked();
    expect(screen.getByRole('radio', { name: /fill in order/i })).not.toBeChecked();
    expect(await screen.findByText(/48.0% -> 48.5%/)).toBeInTheDocument();
    expect(screen.getByText(/over high-water 95.2%/)).toBeInTheDocument();
  });

  it('toggling No new content on a drive saves no_new_content with its mount', async () => {
    renderPage();
    await screen.findByRole('radio', { name: /even fill/i });
    fireEvent.click(await screen.findByRole('switch', { name: 'No new content on /mnt/S8' }));
    fireEvent.click(screen.getByRole('button', { name: /save/i }));
    await waitFor(() =>
      expect(putSettingsSection).toHaveBeenCalledWith('placement', expect.objectContaining({ no_new_content: ['/mnt/S8'] })),
    );
  });

  it('shows over high-water badge for a drive at 95%', async () => {
    renderPage();
    const row = (await screen.findByText('/mnt/S5')).closest('tr') as HTMLElement;
    expect(within(row).getByText(/over high-water/i)).toBeInTheDocument();
    const s3 = screen.getByText('/mnt/S3').closest('tr') as HTMLElement;
    expect(within(s3).queryByText(/over high-water/i)).not.toBeInTheDocument();
  });
});
