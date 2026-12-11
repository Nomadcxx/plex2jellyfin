import { useQuery } from '@tanstack/react-query';
import { getPlacementDrives, PlacementDrives } from '@/lib/api/client';

export const placementKeys = {
  drives: ['placement', 'drives'] as const,
};

export function usePlacementDrives() {
  return useQuery<PlacementDrives>({
    queryKey: placementKeys.drives,
    queryFn: getPlacementDrives,
    refetchInterval: 60_000,
  });
}
