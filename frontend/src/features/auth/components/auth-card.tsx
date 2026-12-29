import type React from 'react';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';

export interface AuthCardProps {
  title: React.ReactNode;
  description?: React.ReactNode;
  children: React.ReactNode;
  maxWidthClassName?: string;
}

/** Shared form shell for sign-in and one-time local initialization. */
export default function AuthCard({
  title,
  description,
  children,
  maxWidthClassName = 'max-w-md',
}: AuthCardProps) {
  return (
    <div className='flex min-h-screen items-center justify-center'>
      <div className='relative flex min-h-screen w-full items-center justify-center'>
        {/* Subtle background texture */}
        <div className='absolute inset-0 opacity-30'>
          <div className='absolute inset-0 bg-[radial-gradient(circle_at_50%_50%,rgba(148,163,184,0.1)_0%,transparent_70%)]'></div>
        </div>

        <div id='auth-card-wrapper' data-testid='auth-card-wrapper' className={`relative z-10 w-full ${maxWidthClassName} px-6 py-8 sm:px-8 sm:py-12`}>
          <Card
            className='animate-fade-in-up border-slate-200/60 bg-white/90 text-slate-800 shadow-xl shadow-slate-900/10 backdrop-blur-sm transition-all duration-500 hover:shadow-2xl hover:shadow-slate-900/15'
            style={
              {
                // Ensure shadcn variable-based components render with dark-on-light colors inside the white card
                '--foreground': '#1e293b', // slate-800
                '--muted-foreground': '#94a3b8', // slate-400 (for placeholders, help texts)
              } as React.CSSProperties
            }
          >
            <CardHeader className='px-6 pt-8 pb-6 text-center sm:px-8 sm:pb-8'>
              <CardTitle className='mb-3 text-2xl font-light text-slate-800 sm:text-3xl'>{title}</CardTitle>
              {description ? (
                <CardDescription className='text-sm leading-relaxed text-slate-600 sm:text-base'>{description}</CardDescription>
              ) : null}
            </CardHeader>
            <CardContent className='px-6 pb-8 sm:px-8'>{children}</CardContent>
          </Card>
        </div>
      </div>
    </div>
  );
}
