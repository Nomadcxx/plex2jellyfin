import { render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { DriveFillCard } from './DriveFillCard';

const getPlacementDrives = vi.fn();

vi.mock('@/lib/api/client', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api/client')>('@/lib/api/client');
  return { ...actual, getPlacementDrives: (...args: unknown[]) => getPlacementDrives(...args) };
});

vi.mock('next/link', () => ({
  default: ({ href, children, ...props }: { href: string; children: React.ReactNode }) => (
    <a href={href} {...props}>
      {children}
    </a>
  ),
}));

function drive(mount: string, fill: number, extra: Record<string, unknown> = {}) {
  return {
    device: mount.length, mount, total_bytes: 100, free_bytes: 100 - fill, fill_percent: fill,
    roots: [], available: true, no_new_content: false, over_high_water: false, error: '', ...extra,
  };
}

describe('DriveFillCard', () => {
  beforeEach(() => getPlacementDrives.mockReset());

  it('DriveFillCard renders a bar per drive and an amber bar over the mark', async () => {
    getPlacementDrives.mockResolvedValue({
      policy: 'even_fill',
      high_water_percent: 92,
      drives: [
        drive('/mnt/S3', 48),
        drive('/mnt/S5', 95, { over_high_water: true }),
        drive('/mnt/S1', 0, { available: false, device: 0, error: 'not mounted' }),
      ],
      next: { movie: null, movie_error: '', show: null, show_error: '' },
    });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <DriveFillCard />
      </QueryClientProvider>,
    );

    const bars = await screen.findAllByRole('progressbar');
    expect(bars).toHaveLength(3);
    expect(screen.getByRole('progressbar', { name: '/mnt/S3' })).toHaveAttribute('data-state', 'ok');
    expect(screen.getByRole('progressbar', { name: '/mnt/S5' })).toHaveAttribute('data-state', 'over');
    expect(screen.getByRole('progressbar', { name: '/mnt/S1' })).toHaveAttribute('data-state', 'unavailable');
    expect(screen.getByText('95%')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /placement/i })).toHaveAttribute('href', '/settings/placement');
  });
});
