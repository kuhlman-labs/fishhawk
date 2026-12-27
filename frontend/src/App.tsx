import { Navigate, Route, Routes, useLocation, useParams } from 'react-router';
import { AuthProvider } from './auth/auth-provider';
import { RequireAuth } from './auth/require-auth';
import { Root } from './routes/root';
import { Login } from './routes/login';
import { AccessDenied } from './routes/access-denied';
import { Now } from './routes/now';
import { AllCampaigns, AllWork } from './routes/all-work';
import { Work } from './routes/work';
import { Evidence } from './routes/evidence';
import { Stage } from './routes/stage';
import { CampaignPage } from './routes/campaign';
import { RecordPage } from './routes/record';
import { RecordEntry } from './routes/record-entry';
import { RecordExport } from './routes/record-export';
import { Repositories } from './routes/repositories';
import { RepositoryRoute } from './routes/repository';
import { CommandRoute } from './routes/command';
import { LimitsRoute } from './routes/limits';
import { DecisionShell } from './decisions/decision-shell';
import { DecisionRoute } from './decisions/decision-route';
import { RequestRoute } from './requests/request-route';
import { workPath } from './work/paths';
import { NotFound } from './routes/not-found';

function ToWork() {
  const { runId = '' } = useParams<{ runId: string }>();
  const { search, hash } = useLocation();
  return <Navigate to={{ pathname: workPath(runId), search, hash }} replace />;
}

function ToRecord() {
  const { search, hash } = useLocation();
  return <Navigate to={{ pathname: '/record', search, hash }} replace />;
}

export function App() {
  return (
    <AuthProvider>
      <Routes>
        <Route path="/login" element={<Login />} />
        <Route path="/access-denied" element={<AccessDenied />} />
        <Route
          path="/"
          element={
            <RequireAuth>
              <Root />
            </RequireAuth>
          }
        >
          <Route index element={<Now />} />
          <Route path="runs" element={<AllWork />} />
          <Route path="runs/:runId" element={<Work />} />
          <Route path="runs/:runId/evidence" element={<Evidence />} />
          {/* Published GitHub comments can link here without a stage id. */}
          <Route path="runs/:runId/stages" element={<ToWork />} />
          <Route path="runs/:runId/stages/:stageId" element={<Stage />} />
          <Route path="campaigns" element={<AllCampaigns />} />
          <Route path="campaigns/:campaignId" element={<CampaignPage />} />
          <Route path="repos" element={<Repositories />} />
          <Route path="repos/:owner/:name" element={<RepositoryRoute />} />
          <Route path="repos/:owner/:name/command" element={<CommandRoute />} />
          <Route path="repos/:owner/:name/limits" element={<LimitsRoute />} />
          <Route path="record" element={<RecordPage />} />
          <Route path="record/export" element={<RecordExport />} />
          <Route path="record/runs/:runId/:sequence" element={<RecordEntry />} />
          <Route path="record/entries/:sequence" element={<RecordEntry />} />
          <Route path="audit" element={<ToRecord />} />
        </Route>
        <Route
          path="/decisions"
          element={
            <RequireAuth>
              <DecisionShell />
            </RequireAuth>
          }
        >
          <Route path=":itemId" element={<DecisionRoute />} />
        </Route>
        <Route
          path="/requests"
          element={
            <RequireAuth>
              <DecisionShell />
            </RequireAuth>
          }
        >
          <Route path="*" element={<RequestRoute />} />
        </Route>
        <Route path="*" element={<NotFound />} />
      </Routes>
    </AuthProvider>
  );
}
