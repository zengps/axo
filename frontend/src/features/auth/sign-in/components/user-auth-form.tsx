import { HTMLAttributes } from 'react';
import { z } from 'zod';
import { useForm } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Form, FormControl, FormField, FormItem, FormLabel, FormMessage } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { PasswordInput } from '@/components/password-input';
import { useSignIn } from '@/features/auth/data/auth';
import { setApiFormErrors } from '@/features/auth/data/form-errors';

type UserAuthFormProps = HTMLAttributes<HTMLFormElement>;

// Create form schema with dynamic validation messages
const createFormSchema = (t: (key: string) => string) =>
  z.object({
    username: z.string().trim().min(1, { message: t('auth.signIn.validation.usernameRequired') }),
    password: z.string().min(1, { message: t('auth.signIn.validation.passwordRequired') }),
    rememberMe: z.boolean(),
  });

export function UserAuthForm({ className, ...props }: UserAuthFormProps) {
  const { t } = useTranslation();
  const signInMutation = useSignIn();

  const formSchema = createFormSchema(t);
  const form = useForm<z.infer<typeof formSchema>>({
    resolver: zodResolver(formSchema),
    defaultValues: {
      username: '',
      password: '',
      rememberMe: false,
    },
  });

  function onSubmit(data: z.infer<typeof formSchema>) {
    form.clearErrors();
    signInMutation.mutate(data, {
      onError: (error) =>
        setApiFormErrors(error, form.setError, { email: 'username', username: 'username', password: 'password' }, t('auth.signIn.error')),
    });
  }

  return (
    <Form {...form}>
      <form onSubmit={form.handleSubmit(onSubmit)} className={cn('grid gap-6', className)} {...props}>
        <FormField
          control={form.control}
          name='username'
          render={({ field }) => (
            <FormItem>
              <FormLabel className='text-sm font-medium text-slate-700'>{t('auth.signIn.form.username.label')}</FormLabel>
              <FormControl>
                <Input
                  type='text'
                  autoComplete='username'
                  spellCheck={false}
                  placeholder={t('auth.signIn.form.username.placeholder')}
                  className='border-slate-300 !bg-white text-slate-800 transition-all duration-300 placeholder:text-slate-400 focus:border-slate-500 focus:!bg-white'
                  data-testid='sign-in-email'
                  {...field}
                />
              </FormControl>
              <FormMessage className='text-red-600' />
            </FormItem>
          )}
        />

        <FormField
          control={form.control}
          name='password'
          render={({ field }) => (
            <FormItem>
              <FormLabel className='text-sm font-medium text-slate-700'>{t('auth.signIn.form.password.label')}</FormLabel>
              <FormControl>
                <PasswordInput
                  autoComplete='current-password'
                  placeholder={t('auth.signIn.form.password.placeholder')}
                  className='border-slate-300 bg-white text-slate-800 backdrop-blur-sm transition-all duration-300 placeholder:text-slate-400 focus:border-slate-500 focus:bg-white'
                  data-testid='sign-in-password'
                  {...field}
                />
              </FormControl>
              <FormMessage className='text-red-600' />
            </FormItem>
          )}
        />

        <FormField
          control={form.control}
          name='rememberMe'
          render={({ field }) => (
            <FormItem className='space-y-1'>
              <div className='flex items-center gap-2'>
                <FormControl>
                  <Checkbox checked={field.value} onCheckedChange={(checked) => field.onChange(checked === true)} disabled={signInMutation.isPending} className='border-slate-400 data-[state=checked]:border-slate-700 data-[state=checked]:bg-slate-700 data-[state=checked]:text-white' />
                </FormControl>
                <FormLabel className='cursor-pointer text-sm font-normal text-slate-700'>{t('auth.signIn.form.rememberMe')}</FormLabel>
              </div>
              <p className='text-xs leading-relaxed text-slate-500'>{t('auth.signIn.form.rememberMeHint')}</p>
            </FormItem>
          )}
        />

        {form.formState.errors.root?.server?.message && (
          <p role='alert' className='text-sm text-red-600' data-testid='sign-in-error'>
            {form.formState.errors.root.server.message}
          </p>
        )}

        <Button
          type='submit'
          className='mt-6 w-full rounded-lg bg-slate-800 px-6 py-3 font-medium text-white shadow-lg transition-all duration-300 hover:bg-slate-700 hover:shadow-xl focus:ring-2 focus:ring-slate-500 focus:ring-offset-2 disabled:opacity-50'
          disabled={signInMutation.isPending}
          data-testid='sign-in-submit'
        >
          {signInMutation.isPending ? (
            <div className='flex items-center justify-center gap-2'>
              <div className='h-4 w-4 animate-spin rounded-full border-2 border-white/30 border-t-white'></div>
              {t('auth.signIn.form.signingIn')}
            </div>
          ) : (
            t('auth.signIn.form.signInButton')
          )}
        </Button>
      </form>
    </Form>
  );
}
