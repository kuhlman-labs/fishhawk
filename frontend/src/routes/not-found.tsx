import { Link } from 'react-router';
import { QuietFrame } from '@/components/quiet-frame';
import { Button } from '@/components/ui/button';
import { PageTitle } from '@/components/ui/page-title';

export function NotFound() {
  return (
    <QuietFrame>
      <div className="space-y-6">
        <PageTitle>Page not found</PageTitle>
        <p>Nothing in Fishhawk has this address. It may be mistyped, or the page may have moved.</p>
        <Button asChild variant="primary" size="touch">
          <Link to="/">Go to Now</Link>
        </Button>
      </div>
    </QuietFrame>
  );
}
