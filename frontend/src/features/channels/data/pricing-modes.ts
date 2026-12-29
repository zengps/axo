export const pricingModes = ['flat_fee', 'usage_per_unit', 'usage_tiered', 'usage_volume', 'usage_context'] as const;
export type PricingMode = (typeof pricingModes)[number];

export function hasPriceTiers(mode?: string) {
  return mode === 'usage_tiered' || mode === 'usage_volume' || mode === 'usage_context';
}
