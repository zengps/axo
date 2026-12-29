import { z } from 'zod';
import type { FieldPath, FieldValues, UseFormSetError } from 'react-hook-form';

const fieldMessageSchema = z.union([z.string(), z.array(z.string()), z.object({ message: z.string() })]);
const fieldErrorsSchema = z.union([
  z.record(z.string(), fieldMessageSchema),
  z.array(
    z.object({
      field: z.string().optional(),
      path: z.union([z.string(), z.array(z.union([z.string(), z.number()]))]).optional(),
      message: z.string(),
    })
  ),
]);
const apiErrorResponseSchema = z.object({
  errors: fieldErrorsSchema.optional(),
  fieldErrors: fieldErrorsSchema.optional(),
});

const getMessage = (value: z.infer<typeof fieldMessageSchema>): string | undefined => {
  if (typeof value === 'string') return value;
  if (Array.isArray(value)) return value[0];
  return value.message;
};

export function setApiFormErrors<T extends FieldValues>(
  error: Error,
  setError: UseFormSetError<T>,
  fields: Record<string, FieldPath<T>>,
  fallbackMessage: string
) {
  setError('root.server', { type: 'server', message: error.message || fallbackMessage });

  const response = apiErrorResponseSchema.safeParse('response' in error ? error.response : undefined);
  if (!response.success) return;

  const setFieldError = (name: string | undefined, value: z.infer<typeof fieldMessageSchema>) => {
    if (!name || !Object.hasOwn(fields, name)) return;
    const message = getMessage(value);
    if (message) setError(fields[name], { type: 'server', message });
  };

  for (const errors of [response.data.errors, response.data.fieldErrors]) {
    if (Array.isArray(errors)) {
      for (const fieldError of errors) {
        const path = Array.isArray(fieldError.path) ? fieldError.path.join('.') : fieldError.path;
        setFieldError(fieldError.field ?? path, fieldError.message);
      }
    } else if (errors) {
      for (const [name, value] of Object.entries(errors)) setFieldError(name, value);
    }
  }
}
