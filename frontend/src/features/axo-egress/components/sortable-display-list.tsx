import { useId, type HTMLAttributes, type ReactNode, type RefAttributes } from 'react';
import { closestCenter, DndContext, KeyboardSensor, MouseSensor, TouchSensor, useSensor, useSensors } from '@dnd-kit/core';
import { restrictToParentElement, restrictToVerticalAxis } from '@dnd-kit/modifiers';
import { arrayMove, SortableContext, sortableKeyboardCoordinates, useSortable, verticalListSortingStrategy } from '@dnd-kit/sortable';
import { CSS } from '@dnd-kit/utilities';
import { useTranslation } from 'react-i18next';

export type DragAreaProps = HTMLAttributes<HTMLDivElement> & RefAttributes<HTMLDivElement> & { 'data-drag-area': string };

export function SortableDisplayList<T>({ items, itemId, itemName, onReorder, children, className }: {
  items: T[];
  itemId: (item: T) => string | number;
  itemName: (item: T) => string;
  onReorder: (items: T[]) => void;
  children: (item: T, dragArea: DragAreaProps) => ReactNode;
  className: string;
}) {
  const id = useId();
  const sensors = useSensors(
    useSensor(MouseSensor, { activationConstraint: { distance: 6 } }),
    useSensor(TouchSensor, { activationConstraint: { delay: 250, tolerance: 6 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates })
  );
  return (
    <DndContext id={id} sensors={sensors} collisionDetection={closestCenter} modifiers={[restrictToVerticalAxis, restrictToParentElement]}
      onDragEnd={({ active, over }) => {
        if (!over || active.id === over.id) return;
        const from = items.findIndex((item) => itemId(item) === active.id);
        const to = items.findIndex((item) => itemId(item) === over.id);
        if (from >= 0 && to >= 0) onReorder(arrayMove(items, from, to));
      }}>
      <SortableContext items={items.map(itemId)} strategy={verticalListSortingStrategy}>
        <div className={className}>
          {items.map((item) => (
            <SortableDisplayItem key={itemId(item)} id={itemId(item)} name={itemName(item)}>
              {(dragArea) => children(item, dragArea)}
            </SortableDisplayItem>
          ))}
        </div>
      </SortableContext>
    </DndContext>
  );
}

function SortableDisplayItem({ id, name, children }: {
  id: string | number;
  name: string;
  children: (dragArea: DragAreaProps) => ReactNode;
}) {
  const { t } = useTranslation();
  const { attributes, listeners, setNodeRef, setActivatorNodeRef, transform, transition, isDragging } = useSortable({ id });
  // Only the summary/title whitespace starts a drag; text and controls retain native behavior.
  const nonDraggable = 'button, a, input, textarea, select, label, span, h3, [contenteditable]:not([contenteditable="false"]), [role="button"], [role="link"]';
  const dragArea: DragAreaProps = {
    ...attributes,
    ref: setActivatorNodeRef,
    role: 'group',
    'aria-label': t('axoEgress.order.drag', { name }),
    'aria-description': t('axoEgress.order.keyboard'),
    'data-drag-area': '',
    onMouseDown: (event) => {
      if (!(event.target instanceof Element) || event.target.closest(nonDraggable)) return;
      event.stopPropagation();
      listeners?.onMouseDown?.(event);
    },
    onTouchStart: (event) => {
      if (!(event.target instanceof Element) || event.target.closest(nonDraggable)) return;
      event.stopPropagation();
      listeners?.onTouchStart?.(event);
    },
    onKeyDown: (event) => {
      if (event.target !== event.currentTarget) return;
      event.stopPropagation();
      listeners?.onKeyDown?.(event);
    },
  };
  return (
    <div ref={setNodeRef} style={{ transform: CSS.Transform.toString(transform), transition, position: 'relative', zIndex: isDragging ? 10 : undefined }}
      className={isDragging ? 'min-w-0 opacity-80' : 'min-w-0'}>
      {children(dragArea)}
    </div>
  );
}
