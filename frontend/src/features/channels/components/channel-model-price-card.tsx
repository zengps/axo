import { memo } from 'react';
import type { Control } from 'react-hook-form';
import { IconCopy, IconTrash } from '@tabler/icons-react';
import type { TFunction } from 'i18next';
import { Button } from '@/components/ui/button';
import { Card, CardContent } from '@/components/ui/card';
import { FormControl, FormField, FormItem, FormLabel, FormMessage } from '@/components/ui/form';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { ModelPriceEditor } from '@/components/model-price-editor';
import { PriceScheduleEditor } from '@/components/price-schedule-editor';
import type { PriceFormData } from '../utils/model-price-editor';

export const ChannelModelPriceCard = memo(function ChannelModelPriceCard({
  availableModels,
  control,
  t,
  priceIndex,
  currencyCode,
  defaultTimezone,
  onAddItem,
  onModelSelected,
  onDuplicatePrice,
  onRemoveItem,
  onRemovePrice,
  onAddVariant,
  onRemoveVariant,
}: {
  availableModels: string[];
  control: Control<PriceFormData>;
  t: TFunction;
  priceIndex: number;
  currencyCode?: string;
  defaultTimezone?: string;
  onAddItem: (priceIndex: number) => void;
  onModelSelected: (priceIndex: number, modelId: string) => boolean;
  onDuplicatePrice: (priceIndex: number) => void;
  onRemoveItem: (priceIndex: number, itemIndex: number) => void;
  onRemovePrice: (priceIndex: number) => void;
  onAddVariant: (priceIndex: number, itemIndex: number) => void;
  onRemoveVariant: (priceIndex: number, itemIndex: number, variantIndex: number) => void;
}) {
  return (
    <Card className='overflow-hidden'>
      <CardContent className='pt-6'>
        {/* Single responsive layout: 1 column on mobile, [model | editors | actions] grid on desktop */}
        <div className='grid grid-cols-1 gap-3 md:grid-cols-[minmax(0,1fr)_minmax(0,3fr)_auto] md:gap-x-4 md:gap-y-3'>
          <div className='flex h-8 min-w-0 items-center justify-between'>
            <FormLabel className='truncate pr-2'>{t('price.model')}</FormLabel>
            <div className='flex gap-1'>
              <Button
                type='button'
                variant='ghost'
                size='icon-sm'
                onClick={() => onDuplicatePrice(priceIndex)}
                title={t('common.actions.duplicate')}
              >
                <IconCopy size={14} />
              </Button>
              <Button
                type='button'
                variant='ghost'
                size='icon-sm'
                className='text-destructive md:hidden'
                onClick={() => onRemovePrice(priceIndex)}
              >
                <IconTrash size={16} />
              </Button>
            </div>
          </div>

          <div className='hidden h-8 min-w-0 items-center md:flex'>
            <FormLabel className='truncate'>{t('price.items')}</FormLabel>
          </div>

          <div className='hidden items-start justify-end md:flex'>
            <Button
              type='button'
              variant='ghost'
              size='icon-sm'
              className='text-destructive'
              onClick={() => onRemovePrice(priceIndex)}
            >
              <IconTrash size={16} />
            </Button>
          </div>

          <div className='min-w-0'>
            <FormField
              control={control}
              name={`prices.${priceIndex}.modelId`}
              render={({ field }) => (
                <FormItem>
                  <Select
                    onValueChange={(value) => {
                      if (onModelSelected(priceIndex, value)) field.onChange(value);
                    }}
                    value={field.value}
                  >
                    <FormControl>
                      <SelectTrigger size='sm' className='h-8 w-full min-w-0' title={field.value || ''}>
                        <SelectValue placeholder={t('price.model')} className='truncate' />
                      </SelectTrigger>
                    </FormControl>
                    <SelectContent>
                      {availableModels.map((model) => (
                        <SelectItem key={model} value={model} title={model}>
                          {model}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <FormMessage />
                </FormItem>
              )}
            />
          </div>

          <div className='min-w-0'>
            <div className='flex h-8 items-center md:hidden'>
              <FormLabel className='truncate'>{t('price.items')}</FormLabel>
            </div>
            <ModelPriceEditor
              control={control}
              priceIndex={priceIndex}
              currencyCode={currencyCode}
              hideHeader
              onAddItem={onAddItem}
              onRemoveItem={onRemoveItem}
              onAddVariant={onAddVariant}
              onRemoveVariant={onRemoveVariant}
            />
            <PriceScheduleEditor
              control={control}
              priceIndex={priceIndex}
              currencyCode={currencyCode}
              defaultTimezone={defaultTimezone}
            />
          </div>

          <div />
        </div>
      </CardContent>
    </Card>
  );
});
