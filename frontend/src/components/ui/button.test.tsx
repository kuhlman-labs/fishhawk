import { render, screen } from '@testing-library/react';
import { expect, it } from 'vitest';
import { Button } from './button';

it.each(['primary', 'secondary'] as const)(
  '%s keeps a visible keyboard focus outline',
  (variant) => {
    render(<Button variant={variant}>Allow</Button>);
    const button = screen.getByRole('button');
    expect(button).toHaveClass('focus-visible:outline-solid', 'focus-visible:outline-2');
    // The older variants' reset would hide the outline again.
    expect(button).not.toHaveClass('focus-visible:outline-none');
  },
);
