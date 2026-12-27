import { render, screen } from '@testing-library/react';
import { expect, it } from 'vitest';
import { Button } from './button';

it.each(['primary', 'secondary'] as const)(
  '%s keeps a visible keyboard focus outline',
  (variant) => {
    render(<Button variant={variant}>Allow</Button>);
    const button = screen.getByRole('button');
    expect(button).toHaveClass('focus-visible:outline-2');
    expect(button).not.toHaveClass('focus-visible:outline-none');
  },
);
