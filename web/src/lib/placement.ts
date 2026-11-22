import { PlacementPolicy } from '@/lib/api/client';

export const placementPolicies: Array<{ value: PlacementPolicy; label: string; description: string }> = [
  { value: 'even_fill', label: 'Even fill', description: 'Keeps drives at similar fill levels (recommended).' },
  { value: 'most_free', label: 'Most free space', description: 'Uses the drive with the most free gigabytes.' },
  { value: 'fill_in_order', label: 'Fill in order', description: 'Fills one drive before starting the next.' },
];
