// Sync Profile Management App
const STATUS_LOAD_TIMEOUT_MS = 15000;
const PROFILE_RETRY_BASE_MS = 5000;
const PROFILE_RETRY_MAX_MS = 60000;
// Global image error handler for cover fallbacks
window.__absHandleImageError = function(img) {
    try {
        const raw = (img.dataset && img.dataset.fallbacks) ? img.dataset.fallbacks : '';
        const list = raw.split('|').filter(Boolean);
        let idx = parseInt(img.dataset.fbIdx || '0', 10);
        if (Number.isNaN(idx)) idx = 0;
        if (idx < list.length - 1) {
            idx += 1;
            img.dataset.fbIdx = String(idx);
            img.src = list[idx];
        } else {
            // Stop further error loops
            img.onerror = null;
            // Final fallback (in case list didn't include it)
            img.src = '/cover-placeholder.svg';
        }
    } catch (e) {
        console.warn('Image fallback handler error:', e);
        img.onerror = null;
        img.src = '/cover-placeholder.svg';
    }
};

class SyncProfileApp {
    constructor() {
        this.users = [];
        this.statuses = Object.create(null);
        this.actionErrors = new Map();
        this.currentEditUser = null;
        this.refreshInterval = null;
        this.currentUser = null;
        this.authEnabled = false;
        // Deployment-wide defaults reported by /api/auth/me, used to seed the
        // new-profile form so it matches the effective fallback values.
        this.deploymentPreserveDNF = true;
        this.createDefaultsInitialized = false;
        this.hasRedirectedToLogin = false;
        this.autoRefreshEnabled = true; // Auto-refresh is enabled by default
        this.statusLoadSequence = 0;
        this.activeStatusLoads = 0;
        this.activeStatusRequests = 0;
        this.statusLoadController = null;
        this.profileLoadFailed = false;
        this.profileRetryFailures = 0;
        this.nextProfileRetryAt = 0;
        this.statusRefreshError = null;
        this.openSummary = null;
        this.statusRefreshQueued = false;
        this.statusRefreshWaiters = [];
        // The public aggregate intentionally omits raw run errors. A terminal
        // card may hydrate its error from the authenticated status route with
        // bounded retries for transient failures.
        this.terminalErrorCache = new Map();
        this.terminalErrorRetries = new Map();
        this.terminalErrorRequests = new Map();
        this.authSessionGeneration = 0;
        this.editProfileRequest = null;
        this.sessionMutationRequests = new Map();
        // A successful start response is authoritative immediately, even if
        // an aggregate request that was already in flight still contains the
        // replaced run. Each entry records the latest status request sequence
        // that was in flight when the start was accepted.
        this.trackedRunIds = new Map();

        this.init();
    }

    // Coerce various representations to boolean with a sensible default
    toBool(value, defaultValue = true) {
        if (value === true || value === false) return value;
        if (typeof value === 'string') {
            const v = value.trim().toLowerCase();
            if (v === 'true') return true;
            if (v === 'false') return false;
            if (v === '1') return true;
            if (v === '0') return false;
        }
        if (value === 1) return true;
        if (value === 0) return false;
        return !!defaultValue;
    }

    profileUrl(profileId, suffix = '') {
        return `/api/profiles/${encodeURIComponent(String(profileId))}${suffix}`;
    }

    isViewer() {
        return Boolean(this.authEnabled && this.currentUser
            && String(this.currentUser.role || '').toLowerCase() === 'viewer');
    }

    beginSessionMutation(key) {
        this.sessionMutationRequests.get(key)?.controller?.abort();
        const request = {
            generation: this.authSessionGeneration,
            controller: typeof AbortController === 'undefined' ? null : new AbortController()
        };
        this.sessionMutationRequests.set(key, request);
        return request;
    }

    isCurrentSessionMutation(key, request) {
        return this.authSessionGeneration === request.generation
            && this.sessionMutationRequests.get(key) === request
            && !request.controller?.signal.aborted;
    }

    finishSessionMutation(key, request) {
        if (this.sessionMutationRequests.get(key) !== request) return false;
        this.sessionMutationRequests.delete(key);
        return true;
    }

    abortSessionMutations() {
        this.sessionMutationRequests.forEach(request => request.controller?.abort());
        this.sessionMutationRequests.clear();
    }

    updateViewerControls() {
        const viewer = this.isViewer();
        const addProfileTab = [...document.querySelectorAll('.tab-button')]
            .find(button => button.getAttribute('onclick') === "showTab('add-user')");
        const addProfileContent = document.getElementById('add-user-tab');

        if (viewer && addProfileContent?.classList.contains('active')) {
            this.showTab('users');
        }
        if (addProfileTab) {
            addProfileTab.hidden = viewer;
            addProfileTab.setAttribute('aria-hidden', String(viewer));
            addProfileTab.style.display = viewer ? 'none' : '';
        }
        if (addProfileContent) {
            addProfileContent.hidden = viewer;
            addProfileContent.setAttribute('aria-hidden', String(viewer));
            addProfileContent.style.display = viewer ? 'none' : '';
        }
        if (viewer && document.getElementById('edit-user-modal')?.style.display === 'block') {
            this.closeEditModal();
        }

        // Re-render already-loaded cards when the session role changes so a
        // viewer never retains controls from a previous authenticated session.
        if (this.users.length > 0) this.renderProfiles();
        if (Object.keys(this.statuses).length > 0) this.renderStatuses();
    }

    // Format a timestamp to relative time (e.g., "5 minutes ago") with fallback
    formatRelativeTime(ts) {
        try {
            if (!ts) return '';
            const date = (ts instanceof Date) ? ts : new Date(ts);
            const now = new Date();
            const diffMs = date.getTime() - now.getTime();
            const seconds = Math.round(diffMs / 1000);
            const absSec = Math.abs(seconds);
            const rtf = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });
            const divisions = [
                { amount: 60, name: 'seconds' },
                { amount: 60, name: 'minutes' },
                { amount: 24, name: 'hours' },
                { amount: 7, name: 'days' },
                { amount: 4.34524, name: 'weeks' },
                { amount: 12, name: 'months' },
                { amount: Number.POSITIVE_INFINITY, name: 'years' }
            ];
            let duration = seconds;
            for (const division of divisions) {
                if (Math.abs(duration) < division.amount) {
                    return rtf.format(Math.round(duration), division.name);
                }
                duration /= division.amount;
            }
            return date.toLocaleString();
        } catch (_) {
            return new Date(ts).toLocaleString();
        }
    }

    async init() {
        try {
            // Set up event listeners first so UI is responsive
            this.setupEventListeners();
            
            // Check authentication status
            const isAuthenticated = await this.checkAuthStatus();
            
            // If auth is enabled but user is not authenticated, we'll be redirected to login
            if (this.authEnabled && !isAuthenticated) {
                // Don't load any data, just show the login UI
                this.updateUserInfo();
                return;
            }
            
            // If we get here, either auth is disabled or user is authenticated
            try {
                // Status loading owns the initial loading state and loads profiles
                // before fetching their statuses.
                await this.loadStatuses();
                
                // Keep retrying if the initial profile request failed.
                if (this.users.length > 0 || this.profileLoadFailed) {
                    this.startAutoRefresh();
                }
            } catch (error) {
                console.error('Error loading data:', error);
                this.showToast('Failed to load data', 'error');
            }
            
            // Ensure UI is up to date
            this.updateUserInfo();
            
        } catch (error) {
            console.error('Error initializing app:', error);
            this.showToast('Failed to initialize application', 'error');
            
            // Make sure we show appropriate UI even if there's an error
            this.updateUserInfo();
        }
    }

    async checkAuthStatus() {
        try {
            // Prevent login loops by checking if we're already on login page
            if (window.location.pathname.endsWith('/login')) {
                // We're on login page, don't do auth checks that might redirect
                this.authEnabled = true;
                this.currentUser = null;
                this.updateUserInfo();
                return false;
            }
            
            // Load current user to determine auth status
            const userLoaded = await this.loadCurrentUser();
            
            if (userLoaded) {
                // User is authenticated
                this.updateUserInfo();
                return true;
            }
            
            // No user loaded - check if we need to redirect to login
            if (this.authEnabled && !this.hasRedirectedToLogin) {
                this.hasRedirectedToLogin = true;
                this.redirectToLogin();
                return false;
            }
            
            // Update UI and return status
            this.updateUserInfo();
            return false;
        } catch (error) {
            console.error('Error checking auth status:', error);
            this.authEnabled = false;
            this.currentUser = null;
            this.updateUserInfo();
            return false;
        }
    }

    async loadCurrentUser() {
        try {
            const response = await fetch('/api/auth/me', {
                method: 'GET',
                credentials: 'include',
                headers: {
                    'Accept': 'application/json',
                    'Cache-Control': 'no-cache',
                    'Pragma': 'no-cache'
                }
            });
            
            if (response.ok) {
                const data = await response.json();
                
                // Handle new authentication response format
                this.authEnabled = data.auth_enabled !== false; // Default to true if not specified
                
                if (data.authenticated && data.user) {
                    this.currentUser = data.user;
                    return true;
                } else {
                    // Not authenticated but auth is enabled
                    this.currentUser = null;
                    return false;
                }
            } else {
                // If we get an error, assume auth is enabled but user not authenticated
                this.currentUser = null;
                this.authEnabled = true;
                return false;
            }
        } catch (error) {
            console.error('Error loading current user:', error);
            // On error, assume auth is disabled
            this.currentUser = null;
            this.authEnabled = false;
            return false;
        }
    }

    redirectToLogin() {
        // Only redirect if we're not already on the login page
        if (!window.location.pathname.endsWith('/login')) {
            const currentPath = window.location.pathname + window.location.search;
            window.location.href = `/login?redirect=${encodeURIComponent(currentPath)}`;
        }
    }

    updateUserInfo() {
        try {
            const userInfoElement = document.getElementById('user-info');
            if (!userInfoElement) {
                console.warn('User info element not found');
                return;
            }

            if (this.authEnabled && this.currentUser) {
                // User is authenticated - show user info and logout button
                // Keycloak might provide different user properties, so we'll check multiple possibilities
                const username = this.currentUser.preferred_username || 
                               this.currentUser.name || 
                               this.currentUser.email || 
                               this.currentUser.username || 
                               'User';
                const userInitial = username.charAt(0).toUpperCase();
                
                userInfoElement.innerHTML = `
                    <div class="user-info">
                        <div class="user-avatar">${userInitial}</div>
                        <span>${this.escapeHtml(username)}</span>
                    </div>
                    <button class="logout-btn" onclick="app.logout()">
                        <span class="btn-icon">🚪</span> Logout
                    </button>
                `;
                
                // Make sure the user is on the right page
                if (window.location.pathname.endsWith('/login')) {
                    window.location.href = '/';
                }
            } else if (this.authEnabled) {
                // Auth is enabled but no user - show login button
                userInfoElement.innerHTML = `
                    <button class="login-btn" onclick="app.redirectToLogin()">
                        <span class="btn-icon">🔑</span> Login
                    </button>
                `;
                
                // If we're not on the login page and auth is required, redirect
                if (!window.location.pathname.endsWith('/login')) {
                    this.redirectToLogin();
                }
            } else {
                // Auth is not enabled - clear the user info area
                userInfoElement.innerHTML = '';
            }
            
            // Trigger a reflow to ensure UI updates
            userInfoElement.offsetHeight;
            this.updateViewerControls();
            
        } catch (error) {
            console.error('Error updating user info:', error);
        }
    }

    async logout() {
        try {
            // Clear local state first to update UI immediately
            this.editProfileRequest?.controller?.abort();
            this.editProfileRequest = null;
            this.currentUser = null;
            this.authEnabled = true;
            this.resetSessionBoundState();
            this.updateUserInfo();
            
            // Show loading state
            this.showLoading();
            
            // Call the logout API
            const response = await fetch('/api/auth/logout', {
                method: 'POST',
                credentials: 'include',
                headers: {
                    'Cache-Control': 'no-cache',
                    'Pragma': 'no-cache'
                }
            });
            
            // Hide loading state
            this.hideLoading();
            
            // Handle response
            if (response.ok) {
                // Stop any auto-refresh
                this.stopAutoRefresh();
                
                // Redirect to login page
                window.location.href = '/login';
            } else {
                const errorData = await response.json().catch(() => ({}));
                console.error('Logout failed:', response.status, errorData);
                this.showToast('Logout failed. Please try again.', 'error');
                
                // Still redirect to login page even if API call fails
                window.location.href = '/login';
            }
        } catch (error) {
            console.error('Logout error:', error);
            this.hideLoading();
            this.showToast('Logout failed. Please try again.', 'error');
            
            // Still redirect to login page on error
            window.location.href = '/login';
        }
    }

    setupEventListeners() {
        const bindProfileActions = (containerId, cardSelector) => {
            const container = document.getElementById(containerId);
            container.addEventListener('click', (event) => {
                const button = event.target.closest('button[data-profile-action]');
                if (!button || !container.contains(button)) return;

                const card = button.closest(cardSelector);
                if (!card || !container.contains(card)) return;
                const profileId = card.dataset.profileId;

                if (this.isViewer() && ['edit', 'delete', 'start', 'cancel'].includes(button.dataset.profileAction)) {
                    return;
                }

                switch (button.dataset.profileAction) {
                    case 'edit': this.editProfile(profileId); break;
                    case 'delete': this.deleteProfile(profileId); break;
                    case 'start': this.startSync(profileId); break;
                    case 'cancel': this.cancelSync(profileId); break;
                    case 'summary': this.toggleSyncSummary(profileId); break;
                    case 'dismiss-error':
                        this.actionErrors.delete(profileId);
                        this.renderStatuses();
                        break;
                }
            });
        };
        bindProfileActions('users-list', '.user-card[data-profile-id]');
        bindProfileActions('sync-status', '.status-card[data-profile-id]');

        document.getElementById('sync-summary-content').addEventListener('click', (event) => {
            const refreshPermissions = event.target.closest('button[data-edition-capability-refresh]');
            if (refreshPermissions) {
                if (!refreshPermissions.disabled) this.refreshOpenEditionCapability();
                return;
            }
            if (!event.target.closest('[data-details-retry]')) return;
            const open = this.openSummary;
            if (open) this.fetchAndRenderDetails({ open, preservePosition: true });
        });

        document.getElementById('sync-summary-content').addEventListener('click', (event) => {
            const button = event.target.closest('button[data-edition-action]');
            if (!button || button.disabled) return;
            const bookId = button.closest('[data-book-id]')?.dataset.bookId;
            if (button.dataset.editionAction === 'forget') this.openForgetDialog(bookId);
            else this.openEditionDialog(bookId);
        });
        const editionModal = document.getElementById('edition-modal');
        if (editionModal) {
            editionModal.addEventListener('click', (event) => {
                if (event.target === editionModal) {
                    this.closeEditionDialog();
                    return;
                }
                const button = event.target.closest('button[data-edition-dialog]');
                if (!button || button.disabled) return;
                switch (button.dataset.editionDialog) {
                    case 'close': this.closeEditionDialog(); break;
                    case 'retry':
                        if (this.editionDialog?.mode === 'create' && !this.isAudibleImportDialog(this.editionDialog)) this.editionDialog.fieldValues = null;
                        this.loadEditionDraft();
                        break;
                    case 'confirm-create': this.submitEditionCreate(); break;
                    case 'check-import': this.checkEditionImport(); break;
                    case 'retry-create': this.submitEditionCreate(); break;
                    case 'confirm-forget': this.submitForget(); break;
                }
            });
            editionModal.addEventListener('keydown', (event) => this.handleEditionDialogKeydown(event));
        }

        // Tab switching
        document.querySelectorAll('.tab-button').forEach(button => {
            button.addEventListener('click', (e) => {
                const tabName = e.target.getAttribute('onclick').match(/'([^']+)'/)[1];
                this.showTab(tabName);
            });
        });

        // Add profile form
        document.getElementById('add-user-form').addEventListener('submit', (e) => {
            e.preventDefault();
            this.handleAddProfile(e);
        });

        // Edit profile form
        document.getElementById('edit-user-form').addEventListener('submit', (e) => {
            e.preventDefault();
            this.handleEditProfile(e);
        });

        // Modal close on background click
        document.getElementById('edit-user-modal').addEventListener('click', (e) => {
            if (e.target.id === 'edit-user-modal') {
                this.closeEditModal();
            }
        });
    }

    showTab(tabName) {
        if (this.isViewer() && tabName === 'add-user') {
            tabName = 'users';
        }
        // Update tab buttons
        document.querySelectorAll('.tab-button').forEach(btn => btn.classList.remove('active'));
        document.querySelector(`[onclick="showTab('${tabName}')"]`).classList.add('active');

        // Update tab content
        document.querySelectorAll('.tab-content').forEach(content => content.classList.remove('active'));
        document.getElementById(`${tabName}-tab`).classList.add('active');

        // Refresh data when switching to relevant tabs
        if (tabName === 'users') {
            this.loadProfiles();
        } else if (tabName === 'sync') {
            this.loadStatuses();
        } else if (tabName === 'add-user') {
            this.applyCreateProfileDefaults();
        }
    }

    // Seed the new-profile form's DNF checkbox from the deployment-wide value so
    // an untouched form inherits the fallback instead of saving an override.
    applyCreateProfileDefaults() {
        const checkbox = document.getElementById('preserve-dnf');
        if (!checkbox) return;
        checkbox.checked = this.deploymentPreserveDNF !== false;
    }

    /**
     * Renders the list of sync profiles in the UI with improved visual design
     */
    renderProfiles() {
        const usersList = document.getElementById('users-list');
        if (!usersList) return;

        if (!this.users || this.users.length === 0) {
            usersList.innerHTML = `
                <div class="empty-state" style="grid-column: 1 / -1; text-align: center; padding: 2rem;">
                    <h3>No sync profiles found</h3>
                    <p>${this.isViewer() ? 'No profiles are available.' : 'Click on "Add Profile" to create a new sync profile.'}</p>
                </div>
            `;
            return;
        }

        usersList.innerHTML = this.users.map(user => {
            const lastSyncISO = user.last_successful_at || null;
            const lastSync = lastSyncISO ? this.formatRelativeTime(lastSyncISO) : 'Never';
            const statusClass = user.active ? 'active' : 'inactive';
            const statusIcon = user.active ? '✓' : '✗';
            
            return `
                <div class="user-card" data-profile-id="${this.escapeHtmlAttribute(user.id)}">
                    <div class="user-card-header">
                        <h3>${this.escapeHtml(user.name || user.id)}</h3>
                        <span class="status-badge ${statusClass}" title="${user.active ? 'Active' : 'Inactive'}">
                            ${statusIcon} ${user.active ? 'Active' : 'Inactive'}
                        </span>
                    </div>
                    
                    <div class="user-card-body">
                        <div class="user-info">
                            <div class="user-info-item">
                                <strong>Profile ID:</strong>
                                <span class="user-id">${this.escapeHtml(user.id)}</span>
                            </div>
                            <div class="user-info-item">
                                <strong>Last Synced:</strong>
                                <span class="last-sync" title="${lastSyncISO ? new Date(lastSyncISO).toLocaleString() : 'Never'}">${lastSync}</span>
                            </div>
                        </div>
                        
                        ${this.isViewer() ? '' : `<div class="user-card-actions">
                            <button class="btn btn-sm btn-icon" data-profile-action="edit" title="Edit Profile">
                                <span class="icon">✏️</span> Edit
                            </button>
                            <button class="btn btn-sm btn-icon btn-danger" data-profile-action="delete" title="Delete Profile">
                                <span class="icon">🗑️</span> Delete
                            </button>
                            <button class="btn btn-sm btn-primary" data-profile-action="start" ${user.active ? '' : 'disabled'}>
                                <span class="icon">🔄</span> Sync Now
                            </button>
                        </div>`}
                    </div>
                </div>
            `;
        }).join('');
    }

    async fetchJsonWithTimeout(url, options = {}) {
        const { signal: requestSignal, timeoutMs, ...fetchOptions } = options;
        if (typeof AbortController === 'undefined') {
            const response = await fetch(url, fetchOptions);
            return { response, data: await response.json() };
        }

        const controller = new AbortController();
        let timedOut = false;
        const timeout = setTimeout(() => {
            timedOut = true;
            controller.abort();
        }, timeoutMs || STATUS_LOAD_TIMEOUT_MS);
        const abortForRequest = () => controller.abort(requestSignal.reason);

        if (requestSignal) {
            if (requestSignal.aborted) {
                abortForRequest();
            } else {
                requestSignal.addEventListener('abort', abortForRequest, { once: true });
            }
        }

        try {
            const response = await fetch(url, { ...fetchOptions, signal: controller.signal });
            const data = await response.json().catch(() => ({}));
            if (controller.signal.aborted) {
                const error = new Error(timedOut ? 'Request timed out' : 'Request aborted');
                error.name = timedOut ? 'TimeoutError' : 'AbortError';
                throw error;
            }
            return { response, data };
        } catch (error) {
            // fetch() rejects with AbortError before reaching the response path.
            // Keep a real timeout distinct from an intentional parent cancellation.
            if (timedOut && error.name === 'AbortError') {
                const timeoutError = new Error('Request timed out');
                timeoutError.name = 'TimeoutError';
                throw timeoutError;
            }
            throw error;
        } finally {
            clearTimeout(timeout);
            requestSignal?.removeEventListener('abort', abortForRequest);
        }
    }

    async loadProfiles({ showLoading = true, statusOwned = false, signal } = {}) {
        const authGeneration = this.authSessionGeneration;
        try {
            if (showLoading) this.showLoading();
            
            // Check authentication status first
            if (this.authEnabled && !this.currentUser) {
                this.resetProfileRetry();
                this.showToast('Please log in to view profiles', 'error');
                this.redirectToLogin();
                return;
            }
            
            const { response, data } = await this.fetchJsonWithTimeout('/api/profiles', {
                method: 'GET',
                credentials: 'include', // Include session cookies
                headers: {
                    'Content-Type': 'application/json'
                },
                signal
            });

            // A session switch may have happened while the request was in
            // flight. Do not let the old response redirect or otherwise
            // mutate the UI for the new session.
            if (authGeneration !== this.authSessionGeneration) return;
            
            // Handle authentication errors specifically
            if (response.status === 401 || response.status === 403) {
                this.resetProfileRetry();
                this.showToast('Authentication required. Please log in.', 'error');
                this.redirectToLogin();
                return;
            }
            
            if (response.ok && data.success) {
                this.resetProfileRetry();
                this.users = data.data;
                this.renderProfiles();
            } else {
                // Handle different types of errors
                if (data.error && data.error.code === 'authentication_required') {
                    this.resetProfileRetry();
                    this.showToast('Authentication required. Please log in.', 'error');
                    this.redirectToLogin();
                } else {
                    const message = 'Failed to load sync profiles: ' + (data.error?.message || data.error || 'Unknown error');
                    if (statusOwned) throw new Error(message);
                    this.showToast(message, 'error');
                }
            }
        } catch (error) {
            if (authGeneration !== this.authSessionGeneration) return;
            if (statusOwned) throw error;
            this.showToast('Error loading sync profiles: ' + error.message, 'error');
        } finally {
            if (showLoading && authGeneration === this.authSessionGeneration) this.hideLoading();
        }
    }

    resetProfileRetry() {
        this.profileLoadFailed = false;
        this.profileRetryFailures = 0;
        this.nextProfileRetryAt = 0;
    }

    async loadStatuses({ silent = false } = {}) {
        // Timer-driven refreshes must never overlap. Keeping the existing
        // request alive also lets its stale-response guard remain effective.
        if (this.activeStatusRequests > 0) {
            if (silent) return;
            this.statusRefreshQueued = true;
            return new Promise(resolve => this.statusRefreshWaiters.push(resolve));
        }
        const authGeneration = this.authSessionGeneration;
        const requestSequence = ++this.statusLoadSequence;
        const controller = typeof AbortController === 'undefined' ? null : new AbortController();
        this.statusLoadController = controller;
        const signal = controller?.signal;
        const isCurrentRequest = () => authGeneration === this.authSessionGeneration
            && requestSequence === this.statusLoadSequence
            && !signal?.aborted;
        this.activeStatusRequests += 1;
        try {
            if (!silent) {
                this.activeStatusLoads += 1;
                this.showLoading();
            }
            // First, get the list of profiles if not already loaded
            if (!this.users || this.users.length === 0) {
                // This status request owns its loading feedback. Avoid letting
                // the nested profile request hide it before statuses finish.
                await this.loadProfiles({ showLoading: false, statusOwned: true, signal });
            }
            
            // If no users, render empty status
            if (!this.users || this.users.length === 0) {
                if (!isCurrentRequest()) return;
                this.statuses = Object.create(null);
                this.pruneTerminalErrorState();
                this.renderStatuses();
                return;
            }
            if (this.authEnabled && !(await this.validateSession(signal))) return;
            const { response, data: result } = await this.fetchJsonWithTimeout('/api/status', { signal });
            // Ignore every response from an earlier authorization boundary,
            // including authentication errors, so stale aggregate requests
            // cannot expire a newly authenticated session.
            if (!isCurrentRequest()) return;
            if (response.status === 401 || response.status === 403) {
                this.handleAuthExpiry();
                return;
            }
            if (!response.ok) throw new Error(`Status request failed (${response.status})`);
            const statusData = result.success ? result.data : result;
            if (!Array.isArray(statusData)) throw new Error('Status response was not an array');

            if (!isCurrentRequest()) return;
            const authorizedProfileIds = this.authEnabled && this.currentUser
                ? new Set(this.users.map(user => String(user?.id ?? '')))
                : null;
            const statuses = Object.create(null);
            statusData.forEach((status) => {
                if (!status || !status.profile_id) return;
                const profileId = String(status.profile_id);
                if (authorizedProfileIds && !authorizedProfileIds.has(profileId)) return;
                const snapshot = status.snapshot || null;
                const trackedRun = this.trackedRunIds.get(profileId);
                const incomingRunId = snapshot?.run_id ? String(snapshot.run_id) : '';
                // Do not let a status request that started before the
                // accepted-start response replace the queued run with the
                // previous terminal report. Once a request started after
                // acceptance responds, its different run (including no run
                // after a server restart) is authoritative and clears the
                // one-shot guard.
                const requestStartedBeforeAcceptance = trackedRun
                    && requestSequence <= trackedRun.acceptedAfterSequence;
                if (requestStartedBeforeAcceptance && incomingRunId !== trackedRun.runId) {
                    const previous = this.statuses[profileId];
                    if (previous?.snapshot?.run_id === trackedRun.runId) statuses[profileId] = previous;
                    return;
                }
                if (trackedRun) this.trackedRunIds.delete(profileId);
                const normalized = {
                    profile_id: status.profile_id,
                    profile_name: status.profile_name || `Profile ${profileId}`,
                    last_attempted_at: status.last_attempted_at || null,
                    last_successful_at: status.last_successful_at || null,
                    snapshot
                };
                const errorKey = this.terminalErrorIdentity(profileId, normalized);
                if (errorKey && this.terminalErrorCache.has(errorKey)) {
                    normalized.terminal_error = this.terminalErrorCache.get(errorKey);
                }
                statuses[profileId] = normalized;
            });
            this.statuses = statuses;
            this.pruneTerminalErrorState();
            this.statusRefreshError = null;
            this.renderStatuses();
            this.refreshOpenSummary();
            this.fetchTerminalErrorFallbacks(signal, authGeneration);

        } catch (error) {
            if (error.name === 'AbortError') return;
            console.error('Error loading sync statuses:', error);
            this.statusRefreshError = error.message;
            // Keep the last good snapshot and its DOM intact during a
            // transient network failure. Only add a passive stale indicator.
            if (this.users.length > 0 && requestSequence === this.statusLoadSequence) {
                this.renderStatuses({ unavailable: true });
                this.renderDetailsStale(this.openSummary);
            }
            if (this.users.length === 0 && requestSequence === this.statusLoadSequence && error.name !== 'AbortError') {
                this.profileLoadFailed = true;
                this.profileRetryFailures = Math.min(this.profileRetryFailures + 1, 5);
                const retryDelay = Math.min(PROFILE_RETRY_BASE_MS * 2 ** (this.profileRetryFailures - 1), PROFILE_RETRY_MAX_MS);
                this.nextProfileRetryAt = Date.now() + retryDelay;
                this.renderStatuses({ unavailable: true });
                this.renderDetailsStale(this.openSummary);
                this.startAutoRefresh();
            }
            if (!silent && requestSequence === this.statusLoadSequence) {
                this.showToast('Error loading statuses: ' + error.message, 'error');
            }
        } finally {
            this.activeStatusRequests -= 1;
            const ownsLoadingUI = requestSequence === this.statusLoadSequence
                && this.statusLoadController === controller
                && !signal?.aborted;
            if (this.statusLoadController === controller) {
                this.statusLoadController = null;
            }
            if (!silent) {
                this.activeStatusLoads -= 1;
                if (this.activeStatusLoads === 0 && ownsLoadingUI) this.hideLoading();
            }
            if (this.activeStatusRequests === 0 && this.statusRefreshQueued) {
                this.statusRefreshQueued = false;
                const waiters = this.statusRefreshWaiters.splice(0);
                this.loadStatuses({ silent: true }).then(() => {
                    waiters.forEach(resolve => resolve());
                });
            }
        }
    }

    terminalErrorIdentity(profileId, status) {
        const snapshot = status?.snapshot || {};
        const state = String(snapshot.state || '').toLowerCase();
        if (state !== 'failed') return null;
        const runId = snapshot.run_id;
        return runId ? JSON.stringify([String(profileId), String(runId)]) : null;
    }

    pruneTerminalErrorState() {
        const liveProfileIds = new Set(this.users.map(user => String(user?.id || '')));
        const currentFailures = new Set();
        Object.entries(this.statuses).forEach(([profileId, status]) => {
            const identity = this.terminalErrorIdentity(profileId, status);
            if (identity) currentFailures.add(identity);
        });
        for (const identity of this.terminalErrorCache.keys()) {
            if (!currentFailures.has(identity)) this.terminalErrorCache.delete(identity);
        }
        for (const identity of this.terminalErrorRetries.keys()) {
            if (!currentFailures.has(identity)) this.terminalErrorRetries.delete(identity);
        }
        for (const profileId of this.actionErrors.keys()) {
            if (!liveProfileIds.has(String(profileId))) this.actionErrors.delete(profileId);
        }
    }

    fetchTerminalErrorFallbacks(signal, authGeneration) {
        Object.entries(this.statuses).forEach(([profileId, status]) => {
            const identity = this.terminalErrorIdentity(profileId, status);
            if (!identity || this.terminalErrorCache.has(identity) || this.terminalErrorRequests.has(identity)) return;
            const retry = this.terminalErrorRetries.get(identity);
            if (retry && retry.retryAt > Date.now()) return;
            const request = this.fetchTerminalError(profileId, identity, signal, authGeneration);
            this.terminalErrorRequests.set(identity, request);
            request.finally(() => {
                if (this.terminalErrorRequests.get(identity) === request) {
                    this.terminalErrorRequests.delete(identity);
                }
            });
        });
    }

    scheduleTerminalErrorRetry(profileId, identity, authGeneration) {
        if (authGeneration !== this.authSessionGeneration
            || this.terminalErrorIdentity(profileId, this.statuses[profileId]) !== identity) return;
        const previous = this.terminalErrorRetries.get(identity);
        const failures = Math.min((previous?.failures || 0) + 1, 6);
        const delay = Math.min(15000 * 2 ** (failures - 1), 300000);
        this.terminalErrorRetries.set(identity, { failures, retryAt: Date.now() + delay });
    }

    async fetchTerminalError(profileId, identity, signal, authGeneration) {
        const runId = JSON.parse(identity)[1];
        try {
            const { response, data: result } = await this.fetchJsonWithTimeout(
                `${this.profileUrl(profileId)}/runs/${encodeURIComponent(runId)}/details`,
                { signal }
            );
            // A terminal-error request can outlive the status load that
            // started it. Ignore every response from an earlier authorization
            // boundary, including authentication errors, so it cannot expire
            // a newly authenticated session.
            if (authGeneration !== this.authSessionGeneration) return;
            if (response.status === 401 || response.status === 403) {
                this.handleAuthExpiry();
                return;
            }
            if (response.status !== 200) throw new Error(`Terminal details request failed (${response.status})`);
            if (!result || result.success !== true || !result.data || typeof result.data !== 'object') {
                throw new Error('Terminal details response was invalid');
            }
            const snapshot = result.data;
            if (String(snapshot.run_id || '') !== runId) {
                throw new Error('Terminal details response was for the wrong run');
            }
            if (Object.prototype.hasOwnProperty.call(snapshot, 'run_error') && typeof snapshot.run_error !== 'string') {
                throw new Error('Terminal details response contained an invalid error');
            }
            if (authGeneration !== this.authSessionGeneration
                || this.terminalErrorIdentity(profileId, this.statuses[profileId]) !== identity) return;
            const error = typeof snapshot.run_error === 'string' ? snapshot.run_error : '';
            this.terminalErrorCache.set(identity, error);
            this.terminalErrorRetries.delete(identity);
            const current = this.statuses[profileId];
            current.terminal_error = error;
            this.renderStatuses();
            this.renderOpenSummaryError(profileId, identity, error);
        } catch (error) {
            if (error.name !== 'AbortError') {
                console.error('Error loading terminal sync status:', error);
            }
            this.scheduleTerminalErrorRetry(profileId, identity, authGeneration);
        }
    }

    renderOpenSummaryError(profileId, identity, error) {
        const open = this.openSummary;
        if (!open || open.profileId !== profileId) return;
        const identityParts = JSON.parse(identity);
        const runId = identityParts[1];
        if (!runId || open.runId !== runId) return;
        const content = document.getElementById('sync-summary-content');
        const summary = content?.querySelector('.sync-summary');
        if (!content || !summary || summary.dataset.runId !== runId) return;
        const viewport = this.captureDetailViewport(content);
        let errorNode = summary.querySelector('[data-run-error]');
        if (!error) {
            errorNode?.remove();
            this.restoreDetailViewport(content, viewport);
            return;
        }
        if (!errorNode) {
            errorNode = document.createElement('div');
            errorNode.dataset.runError = 'true';
            errorNode.className = 'status-message status-error';
            summary.prepend(errorNode);
        }
        errorNode.innerHTML = `<strong>Run error:</strong> ${this.escapeHtml(error)}`;
        this.restoreDetailViewport(content, viewport);
    }

    async validateSession(signal) {
        const previousUserId = this.currentUser?.id == null ? null : String(this.currentUser.id);
        const previousRole = String(this.currentUser?.role || '').trim().toLowerCase();
        try {
            const { response, data } = await this.fetchJsonWithTimeout('/api/auth/me', {
                credentials: 'include',
                headers: {
                    'Accept': 'application/json',
                    'Cache-Control': 'no-cache',
                    'Pragma': 'no-cache'
                },
                signal
            });
            const authEnabled = data.auth_enabled !== false;
            if (response.status === 401 || response.status === 403 || (authEnabled && data.authenticated === false)) {
                this.handleAuthExpiry();
                return false;
            }
            if (response.ok && !authEnabled) {
                this.authEnabled = false;
                this.currentUser = null;
            } else if (response.ok && data.authenticated && data.user) {
                this.currentUser = data.user;
            }
            const deploymentDefaults = data && data.defaults;
            if (deploymentDefaults && typeof deploymentDefaults.preserve_dnf === 'boolean') {
                this.deploymentPreserveDNF = deploymentDefaults.preserve_dnf;
                if (!this.createDefaultsInitialized) {
                    this.createDefaultsInitialized = true;
                    this.applyCreateProfileDefaults();
                }
            }
            const currentUserId = this.currentUser?.id == null ? null : String(this.currentUser.id);
            const currentRole = String(this.currentUser?.role || '').trim().toLowerCase();
            const sessionBoundaryChanged = previousUserId !== currentUserId || previousRole !== currentRole;
            if (sessionBoundaryChanged) {
                this.resetSessionBoundState();
                // This validation runs inside loadStatuses. Queue one fresh
                // request after the stale request unwinds so profile access
                // and status cards are rebuilt for the new authorization
                // boundary.
                this.statusRefreshQueued = true;
                this.updateUserInfo();
            }
            return true;
        } catch (error) {
            if (error.name === 'AbortError') return false;
            // A transient validation failure should not log the user out or
            // replace the last-good aggregate status snapshot.
            return true;
        }
    }

    resetSessionBoundState() {
        this.abortSessionMutations();
        this.editProfileRequest?.controller?.abort();
        this.editProfileRequest = null;
        this.closeEditionDialog(true);
        this.users = [];
        this.statuses = Object.create(null);
        this.closeEditModal();
        this.statusRefreshError = null;
        this.actionErrors.clear();
        this.terminalErrorCache.clear();
        this.terminalErrorRetries.clear();
        this.terminalErrorRequests.clear();
        this.trackedRunIds.clear();
        this.resetProfileRetry();
        this.authSessionGeneration += 1;
        this.statusLoadSequence += 1;
        this.statusLoadController?.abort();
        this.statusRefreshQueued = false;
        this.statusRefreshWaiters.splice(0).forEach(resolve => resolve());
        this.clearOpenSummary();
        this.renderProfiles();
        this.renderStatuses();
    }
    
    renderStatusCard(profileId, status) {
        const snapshot = status.snapshot || {};
        const counts = snapshot.outcome_counts || {};
        const processed = Number(snapshot.processed_so_far || 0);
        const booksTotal = Number(snapshot.books_total || 0);
        const progressPercent = booksTotal > 0 ? Math.min(100, Math.round((processed / booksTotal) * 100)) : 0;
        const hasKnownTotal = booksTotal > 0;
        const hasProcessedBooks = processed > 0;
        const statusState = this.statusPhase(status);
        const statusClass = this.isActiveRunPhase(statusState)
            ? 'syncing'
            : statusState === 'completed'
                ? 'completed'
                : statusState === 'failed' || statusState === 'canceled' ? 'error' : 'idle';
        const statusText = this.formatStatusLabel(statusState, snapshot.dry_run);
        const profileName = status.profile_name || status.profile_id || 'Unknown Profile';
        const actionError = this.actionErrors.get(profileId);
        const hasRun = Boolean(snapshot.run_id);
        const detailsOpen = this.isSyncSummaryOpen(profileId, snapshot.run_id);
        const retryable = statusState === 'failed';
        const categories = this.outcomeCategories(counts);
        const isActiveRun = this.isActiveRunPhase(statusState);
        const isDryRun = this.toBool(snapshot.dry_run, false);
        const runStartedAt = this.timestampOrNull(snapshot.queued_at);
        const lastActivityAt = this.timestampOrNull(snapshot.last_activity_at)
            || this.timestampOrNull(snapshot.last_processed_at);
        const finishedAt = this.timestampOrNull(snapshot.finished_at);
        const lastAttemptedAt = this.timestampOrNull(status.last_attempted_at);
        const lastSuccessfulAt = this.timestampOrNull(status.last_successful_at);
        const fallbackAttemptedAt = runStartedAt ? null : lastAttemptedAt;
        let terminalLabel = '';
        let terminalAt = null;
        if (statusState === 'completed') {
            terminalLabel = isDryRun ? 'Dry run completed' : 'Completed';
            terminalAt = finishedAt || (!isDryRun ? lastSuccessfulAt : null);
        } else if (statusState === 'failed') {
            terminalLabel = 'Failed';
            terminalAt = finishedAt;
        } else if (statusState === 'canceled') {
            terminalLabel = 'Canceled';
            terminalAt = finishedAt;
        }
        const historicalSuccessLabel = isActiveRun ? 'Previous successful sync' : 'Last successful';
        const showHistoricalSuccess = lastSuccessfulAt && (
            isActiveRun
            || !hasRun
            || statusState === 'failed'
            || statusState === 'canceled'
            || (statusState === 'completed' && isDryRun)
        );

        return `
                <div class="status-card ${statusClass}" data-profile-id="${this.escapeHtmlAttribute(profileId)}">
                    <div class="status-header">
                        <h3>${this.escapeHtml(profileName)}</h3>
                        <span class="status-badge">${this.escapeHtml(statusText)}</span>
                    </div>
                    <div class="status-info">
                        ${runStartedAt ? `
                            <div><strong>Run started:</strong> <span class="relative-sync-time" data-timestamp="${this.escapeHtmlAttribute(runStartedAt)}" title="${new Date(runStartedAt).toLocaleString()}">${this.formatRelativeTime(runStartedAt)}</span></div>
                        ` : ''}
                        ${isActiveRun && lastActivityAt ? `
                            <div><strong>Last activity:</strong> <span class="relative-sync-time" data-timestamp="${this.escapeHtmlAttribute(lastActivityAt)}" title="${new Date(lastActivityAt).toLocaleString()}">${this.formatRelativeTime(lastActivityAt)}</span></div>
                        ` : ''}
                        ${terminalAt ? `
                            <div><strong>${terminalLabel}:</strong> <span class="relative-sync-time" data-timestamp="${this.escapeHtmlAttribute(terminalAt)}" title="${new Date(terminalAt).toLocaleString()}">${this.formatRelativeTime(terminalAt)}</span></div>
                        ` : ''}
                        ${fallbackAttemptedAt ? `
                            <div><strong>Last attempted:</strong> <span class="relative-sync-time" data-timestamp="${this.escapeHtmlAttribute(fallbackAttemptedAt)}" title="${new Date(fallbackAttemptedAt).toLocaleString()}">${this.formatRelativeTime(fallbackAttemptedAt)}</span></div>
                        ` : ''}
                        ${showHistoricalSuccess ? `
                            <div><strong>${historicalSuccessLabel}:</strong> <span class="relative-sync-time" data-timestamp="${this.escapeHtmlAttribute(lastSuccessfulAt)}" title="${new Date(lastSuccessfulAt).toLocaleString()}">${this.formatRelativeTime(lastSuccessfulAt)}</span></div>
                        ` : ''}
                        ${hasKnownTotal ? `
                            <div><strong>Processed:</strong> ${processed} of ${booksTotal}</div>
                            <div class="progress-bar">
                                <div class="progress-fill" style="width: ${progressPercent}%"></div>
                            </div>
                        ` : hasProcessedBooks ? `
                            <div><strong>Processed:</strong> ${processed} (total unknown)</div>
                        ` : ''}
                        ${hasRun ? `
                            <div class="sync-summary-stats outcome-counts" aria-label="Sync outcome counts">
                                ${categories.map(category => `<span class="stat ${category.tone}">${category.label}: ${category.count}</span>`).join('')}
                            </div>
                        ` : ''}
                        ${status.message ? `
                            <div class="status-message">${this.escapeHtml(status.message)}</div>
                        ` : ''}
                        ${status.terminal_error ? `
                            <div class="status-message status-error"><strong>Run error:</strong> ${this.escapeHtml(status.terminal_error)}</div>
                        ` : ''}
                        ${status.unavailable || this.statusRefreshError ? `
                            <div class="status-message" role="status">Status unavailable. Showing last known data.</div>
                        ` : ''}
                        ${actionError ? `
                            <div class="action-error" role="alert">
                                <span>${this.escapeHtml(actionError.action)} failed: ${this.escapeHtml(actionError.message)}</span>
                                <button class="btn btn-sm" data-profile-action="dismiss-error" aria-label="Dismiss action error">Dismiss</button>
                            </div>
                        ` : ''}
                    </div>
                    <div class="status-actions">
                        ${this.isViewer() ? '' : (this.isActiveRunPhase(statusState) ? `
                            <button class="btn btn-warning" data-profile-action="cancel">
                                Cancel Sync
                            </button>
                        ` : `
                            <button class="btn btn-primary" data-profile-action="start">
                                ${retryable ? 'Retry Sync' : 'Start Sync'}
                            </button>
                        `)}
                        ${hasRun ? `
                            <button class="btn btn-secondary" data-profile-action="summary" aria-expanded="${detailsOpen}">
                                ${detailsOpen ? 'Hide Details' : 'View Details'}
                            </button>
                        ` : ''}
                    </div>
                </div>
            `;
    }

    statusPhase(status) {
        const state = String(status?.snapshot?.state || 'idle').toLowerCase();
        return ['queued', 'running', 'finalizing', 'completed', 'canceled', 'failed'].includes(state)
            ? state
            : 'idle';
    }

    isActiveRunPhase(state) {
        return ['queued', 'running', 'finalizing'].includes(state);
    }

    formatStatusLabel(state, dryRun = false) {
        const labels = {
            queued: 'Queued',
            running: 'Running',
            finalizing: 'Finalizing',
            completed: 'Completed',
            canceled: 'Canceled',
            failed: 'Failed',
            idle: 'Idle'
        };
        const label = labels[state] || 'Idle';
        return dryRun && this.isActiveRunPhase(state) ? `${label} (dry run)` : label;
    }

    detailsStatusTimestamp(snapshot = {}) {
        const state = String(snapshot.state || '').toLowerCase();
        const timestampCandidates = {
            queued: [snapshot.queued_at],
            running: [snapshot.processing_started_at, snapshot.last_activity_at, snapshot.queued_at],
            finalizing: [snapshot.last_activity_at, snapshot.processing_started_at, snapshot.queued_at],
            completed: [snapshot.finished_at, snapshot.last_activity_at, snapshot.processing_started_at, snapshot.queued_at],
            canceled: [snapshot.finished_at, snapshot.last_activity_at, snapshot.processing_started_at, snapshot.queued_at],
            failed: [snapshot.finished_at, snapshot.last_activity_at, snapshot.processing_started_at, snapshot.queued_at]
        };
        const timestamp = (timestampCandidates[state] || [snapshot.queued_at])
            .map(value => this.timestampOrNull(value))
            .find(Boolean);
        return {
            label: state === 'completed' && this.toBool(snapshot.dry_run, false)
                ? 'Dry run completed'
                : this.formatStatusLabel(state, snapshot.dry_run),
            timestamp
        };
    }

    timestampOrNull(value) {
        if (!value) return null;
        const date = value instanceof Date ? value : new Date(value);
        return Number.isFinite(date.getTime()) && date.getUTCFullYear() > 1 ? value : null;
    }

    outcomeCategories(counts = {}) {
        return [
            { key: 'synced', label: 'Synced', tone: 'success' },
            { key: 'already_current', label: 'Already current', tone: 'info' },
            { key: 'skipped', label: 'Skipped', tone: 'muted' },
            { key: 'needs_review', label: 'Needs review', tone: 'warning' },
            { key: 'not_found', label: 'Not found', tone: 'warning' },
            { key: 'failed', label: 'Failed', tone: 'error' },
            { key: 'would_sync', label: 'Would sync', tone: 'info' }
        ].map(category => ({ ...category, count: Number(counts[category.key] || 0) }));
    }

    updateRelativeSyncTime(card) {
        card.querySelectorAll('.relative-sync-time[data-timestamp]').forEach((relativeTime) => {
            const timestamp = relativeTime.dataset.timestamp;
            if (!timestamp) return;
            relativeTime.textContent = this.formatRelativeTime(timestamp);
            relativeTime.title = new Date(timestamp).toLocaleString();
        });
    }

    renderStatuses({ unavailable = false } = {}) {
        const container = document.getElementById('sync-status');
        if (!container) return;

        if (Object.keys(this.statuses).length === 0) {
            const emptyState = container.querySelector('.status-empty-state');
            if (!emptyState) {
                container.innerHTML = `
                    <div class="text-center status-empty-state" style="grid-column: 1 / -1; padding: 40px;">
                        <h3></h3>
                        <p></p>
                    </div>
                `;
            }
            const state = container.querySelector('.status-empty-state');
            state.querySelector('h3').textContent = unavailable ? 'Unable to load sync statuses' : 'No sync statuses available';
            state.querySelector('p').textContent = unavailable
                ? 'Try refreshing the status in a moment.'
                : 'Add a new sync profile and start syncing to see status information.';
            return;
        }

        const statusArray = Object.entries(this.statuses).filter(([_, status]) => status);
        const existingCards = new Map(
            [...container.querySelectorAll('.status-card[data-profile-id]')]
                .map(card => [card.dataset.profileId, card])
        );
        const retainedProfiles = new Set();
        const activeElement = document.activeElement;
        const scrollPosition = { x: window.scrollX, y: window.scrollY };
        let changed = false;

        // Remove the empty-state message once real status cards are available.
        [...container.children].filter(child => !child.matches('.status-card')).forEach(child => {
            child.remove();
            changed = true;
        });

        statusArray.forEach(([profileId, status], index) => {
            let card = existingCards.get(profileId);
            const snapshotRunId = status.snapshot?.run_id;
            const detailsOpen = this.isSyncSummaryOpen(profileId, snapshotRunId);
            const signature = JSON.stringify([status, this.actionErrors.get(profileId), Boolean(this.statusRefreshError), detailsOpen]);
            const focusInfo = card && activeElement && card.contains(activeElement)
                ? {
                    id: activeElement.id,
                    tagName: activeElement.tagName,
                    action: activeElement.dataset.profileAction,
                    primaryAction: ['start', 'cancel'].includes(activeElement.dataset.profileAction)
                }
                : null;

            if (!card || card.__statusSignature !== signature) {
                const wrapper = document.createElement('div');
                wrapper.innerHTML = this.renderStatusCard(profileId, status).trim();
                const replacement = wrapper.firstElementChild;
                replacement.__statusSignature = signature;
                if (card) {
                    card.replaceWith(replacement);
                } else {
                    container.appendChild(replacement);
                }
                card = replacement;
                changed = true;

                if (focusInfo) {
                    const focusTarget = focusInfo.id
                        ? [...card.querySelectorAll('[id]')].find(element => element.id === focusInfo.id)
                        : [...card.querySelectorAll(focusInfo.tagName)].find(element =>
                            focusInfo.primaryAction
                                ? ['start', 'cancel'].includes(element.dataset.profileAction)
                                : element.dataset.profileAction === focusInfo.action);
                    focusTarget?.focus({ preventScroll: true });
                }
            }

            retainedProfiles.add(profileId);
            this.updateRelativeSyncTime(card);
            const cardAtPosition = container.children[index];
            if (cardAtPosition !== card) {
                container.insertBefore(card, cardAtPosition || null);
                changed = true;
            }
        });

        existingCards.forEach((card, profileId) => {
            if (!retainedProfiles.has(profileId)) {
                card.remove();
                changed = true;
            }
        });

        if (changed && typeof window.scrollTo === 'function') {
            window.scrollTo(scrollPosition.x, scrollPosition.y);
        }
    }

    isSyncSummaryOpen(profileId, runId) {
        return Boolean(runId)
            && this.openSummary?.profileId === profileId
            && this.openSummary?.runId === runId;
    }

    async toggleSyncSummary(profileId) {
        const runId = this.statuses[profileId]?.snapshot?.run_id;
        if (this.isSyncSummaryOpen(profileId, runId)) {
            this.clearOpenSummary();
            this.renderStatuses();
            return;
        }
        await this.showSyncSummary(profileId);
    }
    
    addedEditionStorageKey(profileId) {
        const userId = this.authEnabled ? this.currentUser?.id : 'anonymous';
        return `added-editions:${JSON.stringify([userId, profileId])}`;
    }

    loadAddedEditionBookIds(profileId, runId) {
        try {
            const saved = JSON.parse(window.localStorage.getItem(this.addedEditionStorageKey(profileId)));
            if (saved?.runId === runId && Array.isArray(saved.bookIds)
                && saved.bookIds.every(id => typeof id === 'string')) {
                return new Set(saved.bookIds);
            }
        } catch (_) {
            // Browser storage may be unavailable or contain invalid data.
        }
        return new Set();
    }

    saveAddedEditionBookId(profileId, runId, bookId) {
        const bookIds = this.loadAddedEditionBookIds(profileId, runId);
        bookIds.add(String(bookId));
        try {
            window.localStorage.setItem(this.addedEditionStorageKey(profileId), JSON.stringify({
                runId, bookIds: [...bookIds]
            }));
        } catch (_) {
            // Keep the successful create usable even when storage is blocked.
        }
    }

    async showSyncSummary(profileId) {
        const status = this.statuses[profileId];
        const runId = status?.snapshot?.run_id;
        if (!status || !runId) {
            console.error('No current sync run found for profile:', profileId);
            return;
        }

        const container = document.getElementById('sync-summary-container');
        if (!container) return;
        const previous = this.openSummary;
        const sameRun = previous?.profileId === profileId && previous?.runId === runId;
        previous?.detailsController?.abort();
        this.openSummary = {
            profileId,
            runId,
            generation: (previous?.generation || 0) + 1,
            expandedIds: sameRun ? previous.expandedIds : new Set(),
            expandedOutcomes: sameRun && previous.expandedOutcomes instanceof Set ? previous.expandedOutcomes : new Set(),
            addedEditionBookIds: sameRun ? previous.addedEditionBookIds : this.loadAddedEditionBookIds(profileId, runId),
            editionCapability: null,
            editionCapabilityLoaded: false,
            scrollTop: 0
        };
        const open = this.openSummary;
        this.renderStatuses();
        if (!sameRun) this.renderDetailsState('loading', open);
        this.loadEditionCapability(open);
        await this.fetchAndRenderDetails({ open });
        if (!sameRun && this.openSummary === open) container.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }

    async refreshOpenSummary() {
        if (!this.openSummary) return;
        const status = this.statuses[this.openSummary.profileId];
        const runId = status?.snapshot?.run_id;
        if (!runId) {
            this.clearOpenSummary();
            return;
        }
        // Advance the run generation so an older details response can never
        // clear or publish the new run.
        if (runId !== this.openSummary.runId) {
            const previous = this.openSummary;
            previous.detailsController?.abort();
            // Keep the profile-scoped capability request/session alive across
            // run changes. Incrementing generation still invalidates details
            // responses for the previous run.
            previous.runId = runId;
            previous.generation += 1;
            previous.expandedIds = new Set();
            previous.expandedOutcomes = new Set();
            previous.addedEditionBookIds = this.loadAddedEditionBookIds(previous.profileId, runId);
            previous.scrollTop = 0;
            previous.detailsController = null;
            previous.loading = false;
            previous.renderedRunId = null;
            previous.records = new Map();
            this.renderDetailsState('loading', previous);
            if (!previous.editionCapabilityLoaded && !previous.editionCapabilityRefreshing) this.loadEditionCapability(previous);
        }
        await this.fetchAndRenderDetails({ open: this.openSummary, preservePosition: true });
    }

    clearOpenSummary() {
        this.openSummary?.detailsController?.abort();
        this.openSummary?.expandedIds?.clear();
        this.openSummary?.expandedOutcomes?.clear();
        this.openSummary = null;
        const container = document.getElementById('sync-summary-container');
        const content = document.getElementById('sync-summary-content');
        const tabs = document.getElementById('sync-summary-tabs');
        if (content) content.replaceChildren();
        if (tabs) tabs.replaceChildren();
        if (container) container.style.display = 'none';
    }

    async loadEditionCapability(open) {
        const authGeneration = this.authSessionGeneration;
        const requestGeneration = (open.editionCapabilityRequestGeneration || 0) + 1;
        open.editionCapabilityRequestGeneration = requestGeneration;
        try {
            const { response, data } = await this.fetchJsonWithTimeout(
                this.profileUrl(open.profileId, '/edition-capability'),
                { credentials: 'include' }
            );
            if (authGeneration !== this.authSessionGeneration || this.openSummary !== open || open.editionCapabilityRequestGeneration !== requestGeneration) return;
            open.editionCapability = response.ok && data?.success ? data.data : null;
        } catch (_) {
            if (authGeneration !== this.authSessionGeneration || this.openSummary !== open || open.editionCapabilityRequestGeneration !== requestGeneration) return;
            // A failed probe is treated as unverified, so creation remains
            // available and the create response remains authoritative.
            open.editionCapability = null;
        }
        open.editionCapabilityLoaded = true;
        this.refreshEditionActionStates(open);
    }

    refreshEditionActionStates(open) {
        if (this.openSummary !== open) return;
        const content = document.getElementById('sync-summary-content');
        const capabilityRefresh = content?.querySelector?.('[data-edition-capability-refresh]');
        if (open.runContext?.editionActionsUnavailable) {
            if (capabilityRefresh) capabilityRefresh.disabled = true;
            return;
        }
        if (capabilityRefresh) {
            const dryRun = open.editionCapability?.dry_run ?? open.runContext?.dryRun;
            capabilityRefresh.hidden = Boolean(dryRun);
            capabilityRefresh.disabled = !open.editionCapabilityLoaded || Boolean(dryRun) || Boolean(open.editionCapabilityRefreshing);
            capabilityRefresh.textContent = open.editionCapabilityRefreshing ? 'Checking…' : 'Refresh permissions';
        }
        content?.querySelectorAll('[data-edition-action="add"]').forEach(button => {
            const bookId = button.closest('[data-book-id]')?.dataset.bookId;
            const record = open.records?.get(String(bookId));
            if (!record) return;
            if (record.edition_added === true || open.addedEditionBookIds?.has(String(bookId))) {
                button.outerHTML = '<span class="edition-added" role="status">Hardcover Edition Added</span>';
                return;
            }
            const pendingRecovery = this.editionRequestState(record, open);
            if (pendingRecovery) {
                button.textContent = this.editionRequestLabel(pendingRecovery);
                button.disabled = false;
                button.removeAttribute('title');
                return;
            }
            const reason = this.editionActionDisabledReason(record, open);
            button.disabled = Boolean(reason);
            if (reason) button.title = reason;
            else button.removeAttribute('title');
        });
    }

    async refreshOpenEditionCapability() {
        const open = this.openSummary;
        const dryRun = open?.editionCapability?.dry_run ?? open?.runContext?.dryRun;
        if (!open || open.editionCapabilityRefreshing || this.isViewer() || dryRun) return;
        open.editionCapabilityRefreshing = true;
        const authGeneration = this.authSessionGeneration;
        const requestGeneration = (open.editionCapabilityRequestGeneration || 0) + 1;
        open.editionCapabilityRequestGeneration = requestGeneration;
        this.refreshEditionActionStates(open);
        try {
            const { response, data } = await this.fetchJsonWithTimeout(
                this.profileUrl(open.profileId, '/edition-capability/refresh'),
                { method: 'POST', credentials: 'include' }
            );
            if (authGeneration !== this.authSessionGeneration || this.openSummary !== open
                || open.editionCapabilityRequestGeneration !== requestGeneration) return;
            if (response.status === 401 || response.status === 403) {
                this.handleAuthExpiry();
                return;
            }
            if (response.ok && data?.success) {
                open.editionCapability = data.data;
                open.editionCapabilityLoaded = true;
            } else {
                this.showToast(this.apiErrorMessage(data, `Could not refresh permissions (HTTP ${response.status}).`), 'error');
            }
        } catch (_) {
            if (authGeneration === this.authSessionGeneration && this.openSummary === open
                && open.editionCapabilityRequestGeneration === requestGeneration) {
                this.showToast('Could not refresh permissions. Try again.', 'error');
            }
        } finally {
            if (authGeneration === this.authSessionGeneration && this.openSummary === open
                && open.editionCapabilityRequestGeneration === requestGeneration) {
                open.editionCapabilityRefreshing = false;
                this.refreshEditionActionStates(open);
            }
        }
    }

    captureDetailViewport(content) {
        const viewportHeight = window.innerHeight || document.documentElement.clientHeight || 0;
        const visible = (element) => {
            const rect = element.getBoundingClientRect();
            return rect.bottom > 0 && rect.top < viewportHeight;
        };
        const book = [...content.querySelectorAll('[data-book-id]')].find(visible);
        const outcome = book ? null : [...content.querySelectorAll('[data-outcome]')].find(visible);
        const anchor = book
            ? { type: 'book', value: book.dataset.bookId, top: book.getBoundingClientRect().top }
            : outcome
                ? { type: 'outcome', value: outcome.dataset.outcome, top: outcome.getBoundingClientRect().top }
                : null;
        return {
            windowX: window.scrollX || 0,
            windowY: window.scrollY || 0,
            contentTop: content.scrollTop || 0,
            anchor
        };
    }

    restoreDetailViewport(content, state) {
        if (!content || !state) return;
        content.scrollTop = state.contentTop;
        if (typeof window.scrollTo === 'function') window.scrollTo(state.windowX, state.windowY);
        if (!state.anchor) return;
        const elements = state.anchor.type === 'book'
            ? [...content.querySelectorAll('[data-book-id]')]
            : [...content.querySelectorAll('[data-outcome]')];
        const anchor = elements.find(element => (state.anchor.type === 'book'
            ? element.dataset.bookId === state.anchor.value
            : element.dataset.outcome === state.anchor.value));
        if (!anchor || typeof window.scrollTo !== 'function') return;
        const delta = anchor.getBoundingClientRect().top - state.anchor.top;
        if (Number.isFinite(delta) && delta !== 0) {
            window.scrollTo(state.windowX, state.windowY + delta);
        }
    }

    handleAuthExpiry() {
        this.authEnabled = true;
        this.currentUser = null;
        this.resetSessionBoundState();
        this.stopAutoRefresh();
        this.showToast('Authentication required. Please log in.', 'error');
        this.redirectToLogin();
    }

    renderDetailsState(state, open) {
        if (!open || this.openSummary !== open) return;
        const container = document.getElementById('sync-summary-container');
        const content = document.getElementById('sync-summary-content');
        const tabs = document.getElementById('sync-summary-tabs');
        if (!container || !content || !tabs) return;
        container.style.display = 'block';
        tabs.innerHTML = `<button class="tab-button active" type="button">${this.escapeHtml(this.statuses[open.profileId]?.profile_name || `Profile ${open.profileId}`)}</button>`;
        const isError = state === 'error';
        content.innerHTML = `
            <div class="details-state" data-run-id="${this.escapeHtmlAttribute(open.runId)}" role="status" aria-live="polite">
                <p>${isError ? 'Run details could not be loaded.' : 'Loading run details…'}</p>
                ${isError ? `<button type="button" class="btn btn-secondary" data-details-retry>Retry</button>` : ''}
            </div>`;
    }

    renderDetailsStale(open, message = '') {
        if (!open || this.openSummary !== open) return;
        const summary = document.querySelector('#sync-summary-content .sync-summary');
        if (!summary || summary.dataset.runId !== open.runId) return;
        const content = document.getElementById('sync-summary-content');
        const viewport = content ? this.captureDetailViewport(content) : null;
        let state = summary.querySelector('[data-details-refresh-state]');
        if (!state) {
            state = document.createElement('div');
            state.dataset.detailsRefreshState = 'stale';
            state.className = 'details-refresh-state';
            summary.prepend(state);
        }
        state.setAttribute('role', 'status');
        state.setAttribute('aria-live', 'polite');
        state.innerHTML = `<span>Status may be stale${message ? `: ${this.escapeHtml(message)}` : ''}.</span> <button type="button" class="btn btn-sm" data-details-retry>Retry</button>`;
        this.restoreDetailViewport(content, viewport);
    }

    async fetchAndRenderDetails({ open = this.openSummary, preservePosition = false } = {}) {
        if (!open || open.loading) return;
        const authGeneration = this.authSessionGeneration;
        const requestGeneration = open.generation;
        const requestRunId = open.runId;
        const editionActionRevision = open.editionActionRevision || 0;
        const requestController = typeof AbortController === 'undefined' ? null : new AbortController();
        open.detailsController = requestController;
        open.loading = true;
        const content = document.getElementById('sync-summary-content');
        const container = document.getElementById('sync-summary-container');
        try {
            const { response, data: result } = await this.fetchJsonWithTimeout(
                `${this.profileUrl(open.profileId)}/runs/${encodeURIComponent(requestRunId)}/details`,
                { signal: requestController?.signal }
            );
            // Ignore every response from an earlier authorization boundary,
            // including authentication errors, so stale detail requests cannot
            // expire a newly authenticated session.
            if (authGeneration !== this.authSessionGeneration) return;
            const snapshot = result.success ? result.data : result;
            if (response.status === 401 || response.status === 403) {
                this.handleAuthExpiry();
                return;
            }
            const currentRunId = this.statuses[open.profileId]?.snapshot?.run_id;
            const currentRequest = this.openSummary === open && open.generation === requestGeneration && open.runId === requestRunId;
            const replacingRun = !open.renderedRunId || open.renderedRunId !== requestRunId;
            if (!currentRequest) return;
            if ((open.editionActionRevision || 0) !== editionActionRevision) return;
            if (!response.ok || !snapshot || snapshot.run_id !== requestRunId || currentRunId !== requestRunId) {
                if (replacingRun) this.renderDetailsState('error', open);
                else this.renderDetailsStale(open, `refresh failed (${response.status})`);
                return;
            }
            const viewport = preservePosition && content ? this.captureDetailViewport(content) : null;
            if (viewport) open.viewport = viewport;
            const activeElement = document.activeElement;
            if (activeElement && content?.contains(activeElement)) {
                open.focus = {
                    bookId: activeElement.closest('[data-book-id]')?.dataset.bookId,
                    outcome: activeElement.closest('[data-outcome-category]')?.dataset.outcomeCategory,
                    tagName: activeElement.tagName,
                    className: activeElement.className
                };
            }
            this.renderDetailsSnapshot(snapshot);
            container.style.display = 'block';
            this.restoreDetailViewport(content, open.viewport);
            if (open.focus) {
                const candidates = content ? [...content.querySelectorAll(open.focus.tagName)] : [];
                const target = candidates.find(element => open.focus.bookId
                    ? element.closest('[data-book-id]')?.dataset.bookId === open.focus.bookId
                    : open.focus.outcome
                        ? element.dataset.outcomeCategory === open.focus.outcome
                        : element.className === open.focus.className);
                target?.focus({ preventScroll: true });
            }
        } catch (error) {
            const currentRequest = this.openSummary === open && open.generation === requestGeneration && open.runId === requestRunId;
            if (error.name !== 'AbortError' && currentRequest) {
                if (!open.renderedRunId || open.renderedRunId !== requestRunId) this.renderDetailsState('error', open);
                else this.renderDetailsStale(open, error.message);
                console.error('Error loading sync run details:', error);
            }
        } finally {
            if (open.generation === requestGeneration && open.runId === requestRunId) {
                open.loading = false;
                if (open.detailsController === requestController) open.detailsController = null;
            }
        }
    }

    renderDetailsSnapshot(snapshot) {
        const open = this.openSummary;
        const content = document.getElementById('sync-summary-content');
        const tabs = document.getElementById('sync-summary-tabs');
        if (!open || !content || !tabs) return;
        if (!(open.expandedOutcomes instanceof Set)) open.expandedOutcomes = new Set();
        open.renderedRunId = snapshot.run_id;
        const editionActionsUnavailable = snapshot.edition_actions_unavailable === true;
        open.runContext = { runId: snapshot.run_id, state: String(snapshot.state || '').toLowerCase(), dryRun: this.toBool(snapshot.dry_run, false), editionActionsUnavailable };
        const dialog = this.editionDialog;
        if (dialog && dialog.profileId === open.profileId && String(dialog.runId) === String(snapshot.run_id)) {
            dialog.editionActionsUnavailable = editionActionsUnavailable;
            if (editionActionsUnavailable && !dialog.busy) this.closeEditionDialog();
            else if (editionActionsUnavailable) this.showEditionDialog();
        }
        open.records = new Map((snapshot.book_outcomes || []).map(record => [String(record.book_id), record]));
        // Fresh details are authoritative, including when a saved match was forgotten.
        open.addedEditionBookIds = new Set((snapshot.book_outcomes || [])
            .filter(record => record.edition_added === true).map(record => String(record.book_id)));
        for (const record of snapshot.book_outcomes || []) {
            if (record.edition_added === true) this.clearPendingEditionRecovery(open.profileId, snapshot.run_id, record.book_id);
        }
        const categories = this.outcomeCategories(snapshot.outcome_counts || {});
        const records = new Map((snapshot.book_outcomes || []).map(record => [record.book_id, record]));
        tabs.innerHTML = `<button class="tab-button active" type="button">${this.escapeHtml(this.statuses[open.profileId]?.profile_name || `Profile ${open.profileId}`)}</button>`;
        const snapshotState = String(snapshot.state || '').toLowerCase();
        const statusTimestamp = this.detailsStatusTimestamp(snapshot);
        const unresolved = Number(snapshot.outcome_counts?.needs_review || 0) + Number(snapshot.outcome_counts?.not_found || 0) + Number(snapshot.outcome_counts?.failed || 0);
        const groups = categories.map(category => {
            const groupRecords = [...records.values()].filter(record => record.outcome === category.key);
            return { ...category, records: groupRecords };
        });
        const audiobookshelfURL = snapshot.audiobookshelf_url || '';
        const groupsHtml = groups.map(group => {
            const emptyMessage = group.key === 'not_found'
                ? this.isActiveRunPhase(snapshotState)
                    ? 'No missing books reported in this run so far.'
                    : 'No missing books reported in this run.'
                : 'No books in this category.';
            return `
            <details class="summary-section outcome-group" data-outcome="${group.key}" ${open.expandedOutcomes.has(group.key) ? 'open' : ''}>
                <summary data-outcome-category="${group.key}"><span>${group.label}</span><span class="stat ${group.tone}">${group.count}</span></summary>
                <div class="book-list">${group.records.length ? group.records.map(record => this.renderOutcomeRecord(record, audiobookshelfURL)).join('') : `<p class="empty-state">${emptyMessage}</p>`}</div>
            </details>`;
        }).join('');
        let statusMessage = 'Run status is unavailable.';
        if (snapshotState === 'completed') {
            statusMessage = unresolved === 0
                ? 'This run completed without unresolved or failed outcomes.'
                : `This run completed with ${unresolved} ${unresolved === 1 ? 'outcome that needs' : 'outcomes that need'} attention.`;
        } else if (snapshotState === 'failed') {
            statusMessage = 'This run failed before it could complete.';
        } else if (snapshotState === 'canceled') {
            statusMessage = 'This run was canceled.';
        } else if (snapshotState === 'queued') {
            statusMessage = 'Sync accepted and queued; processing has not started yet.';
        } else if (snapshotState === 'running') {
            statusMessage = 'Currently syncing.';
        } else if (snapshotState === 'finalizing') {
            statusMessage = 'Finalizing sync results.';
        }
        const runError = snapshot.run_error || this.statuses[open.profileId]?.terminal_error || '';
        const capabilityRefreshDryRun = open.editionCapability?.dry_run ?? open.runContext.dryRun;
        const capabilityRefreshAction = this.isViewer() || editionActionsUnavailable ? '' : `<button type="button" class="btn btn-secondary" data-edition-capability-refresh ${!open.editionCapabilityLoaded || capabilityRefreshDryRun ? 'disabled' : ''} ${open.editionCapabilityRefreshing ? 'disabled' : ''}>${open.editionCapabilityRefreshing ? 'Checking…' : 'Refresh permissions'}</button>`;
        content.innerHTML = `
            <div class="sync-summary" data-run-id="${this.escapeHtmlAttribute(snapshot.run_id)}">
                <div class="summary-header"><h3>Run details</h3><div class="last-sync">${this.escapeHtml(statusTimestamp.label)}${statusTimestamp.timestamp ? `: ${new Date(statusTimestamp.timestamp).toLocaleString()}` : ''}</div>${capabilityRefreshAction}</div>
                <p class="status-message">${statusMessage}</p>
                ${editionActionsUnavailable ? '<p class="status-message status-error" role="status">Edition actions are unavailable because saved sync state could not be read. Edition actions are disabled for this run; inspect Hardcover manually.</p>' : ''}
                ${runError ? `<div class="status-message status-error" data-run-error><strong>Run error:</strong> ${this.escapeHtml(runError)}</div>` : ''}
                <div class="summary-stats">${groups.map(group => `<div class="stat-item ${group.tone}"><span class="stat-value">${group.count}</span><span class="stat-label">${group.label}</span></div>`).join('')}</div>
                ${groupsHtml}
                ${this.renderCollectionResults(snapshot)}
            </div>`;
        content.querySelectorAll('details.outcome-group').forEach(group => {
            group.addEventListener('toggle', () => {
                if (group.open) open.expandedOutcomes.add(group.dataset.outcome);
                else open.expandedOutcomes.delete(group.dataset.outcome);
            });
        });
    }

    renderCollectionResults(snapshot) {
        const results = snapshot.collection_results || [];
        const error = snapshot.collection_error || '';
        const only = snapshot.collection_only === true;

        if (!results.length && !error && !only) return '';

        let html = '<details class="summary-section collection-results"><summary>Collection Sync</summary>';
        if (only) {
            html += '<p class="status-message">Collection-only mode: progress sync was bypassed.</p>';
        }
        if (error) {
            html += `<div class="status-message status-error"><strong>Collection error:</strong> ${this.escapeHtml(error)}</div>`;
        }
        for (const target of results) {
            const added = (target.added || []).length;
            const removed = (target.removed || []).length;
            const reordered = (target.ordered_ids || []).length > 0;
            const held = target.held || 0;
            const unmatched = target.unmatched || 0;
            const targetError = target.error || '';
            html += `<div class="collection-target" style="margin:0.5rem 0;padding:0.5rem;border:1px solid var(--border);border-radius:4px;">`;
            html += `<strong>${this.escapeHtml(target.target_key || target.collection_id || 'target')}</strong>`;
            if (target.dry_run) html += ' <em>(dry run)</em>';
            html += `<div style="margin-top:0.25rem;">`;
            if (added) html += `<span class="stat" style="margin-right:0.5rem;">+${added} added</span>`;
            if (removed) html += `<span class="stat" style="margin-right:0.5rem;">−${removed} removed</span>`;
            if (held) html += `<span class="stat" style="margin-right:0.5rem;">${held} held</span>`;
            if (unmatched) html += `<span class="stat" style="margin-right:0.5rem;">${unmatched} unmatched</span>`;
            if (reordered && !targetError) html += `<span class="stat" style="margin-right:0.5rem;">${target.dry_run ? 'would update order' : 'order updated'}</span>`;
            if (!added && !removed && !reordered && !held && !unmatched && !targetError) html += '<span class="stat">no changes</span>';
            html += '</div>';
            if (targetError) {
                html += `<div class="status-message status-error" style="margin-top:0.25rem;">${this.escapeHtml(targetError)}</div>`;
            }
            const ambiguous = target.ambiguous || [];
            if (ambiguous.length) {
                html += '<div style="margin-top:0.25rem;font-size:0.85em;">';
                for (const entry of ambiguous) {
                    html += `<div>⚠ ${this.escapeHtml(entry.hardcover_title || entry.hardcover_book_id)}: ${this.escapeHtml(entry.reason || 'ambiguous')}</div>`;
                }
                html += '</div>';
            }
            const unmatchedEntries = target.unmatched_entries || [];
            if (unmatchedEntries.length) {
                html += '<div style="margin-top:0.25rem;font-size:0.85em;">';
                for (const entry of unmatchedEntries) {
                    html += `<div>• ${this.escapeHtml(entry.hardcover_title || entry.hardcover_book_id)}: ${this.escapeHtml(entry.reason || 'unmatched')}</div>`;
                }
                html += '</div>';
            }
            html += '</div>';
        }
        html += '</details>';
        return html;
    }

    renderHardcoverCandidate(record, actionsHTML = '') {
        if (!record || typeof record !== 'object') return actionsHTML;

        const value = (raw) => {
            if (typeof raw === 'string') return raw.trim();
            if (typeof raw === 'number' && Number.isFinite(raw)) return String(raw);
            return '';
        };
        const title = value(record.hardcover_title);
        const author = value(record.hardcover_author);
        const publishedYear = value(record.hardcover_published_year);
        const slug = value(record.hardcover_slug);
        const series = value(record.hardcover_series);
        const seriesNumber = value(record.hardcover_series_number);
        const coverURL = value(record.hardcover_cover_url);
        const hardcoverURL = slug
            ? `https://hardcover.app/books/${encodeURIComponent(slug)}`
            : '';
        const fields = [];
        const addField = (label, rawValue) => {
            const fieldValue = value(rawValue);
            if (fieldValue) {
                fields.push(`<span><strong>${label}:</strong> ${this.escapeHtml(fieldValue)}</span>`);
            }
        };

        if (title) {
            const titleHTML = hardcoverURL
                ? `<a href="${this.escapeHtmlAttribute(hardcoverURL)}" target="_blank" rel="noopener noreferrer">${this.escapeHtml(title)}</a>`
                : this.escapeHtml(title);
            fields.push(`<span><strong>Title:</strong> ${titleHTML}</span>`);
        }
        addField('Author', author);
        addField('Published', publishedYear);
        addField('Slug', slug);
        addField('Series', this.formatSeries(series, seriesNumber));

        const coverIsHTTP = /^https?:\/\//i.test(coverURL) && !coverURL.includes('|');
        const coverHTML = coverIsHTTP
            ? `<img src="${this.escapeHtmlAttribute(coverURL)}"
                    data-fallbacks="${this.escapeHtmlAttribute(`${coverURL}|/cover-placeholder.svg`)}"
                    data-fb-idx="0"
                    alt="${this.escapeHtmlAttribute(`Hardcover cover${title ? ` for ${title}` : ''}`)}"
                    class="book-cover"
                    loading="lazy"
                    decoding="async"
                    onerror="window.__absHandleImageError && window.__absHandleImageError(this)">`
            : '';

        if (!fields.length && !coverHTML) return actionsHTML;
        const detailsColumn = fields.length || actionsHTML
            ? `<div class="hardcover-candidate-details">${fields.length ? `<div class="book-meta">${fields.join('')}</div>` : ''}${actionsHTML}</div>`
            : '';
        return `<section class="hardcover-candidate" aria-label="Hardcover candidate">
            <h4>Hardcover candidate</h4>
            <div class="hardcover-candidate-content">
                ${coverHTML ? `<div class="hardcover-candidate-cover">${coverHTML}</div>` : ''}
                ${detailsColumn}
            </div>
        </section>`;
    }

    buildAudiobookshelfItemURL(baseURL, bookId) {
        const itemId = String(bookId || '').trim();
        if (!baseURL || !itemId) return '';

        try {
            const url = new URL(String(baseURL).trim());
            if (url.protocol !== 'http:' && url.protocol !== 'https:') return '';
            url.pathname = `${url.pathname.replace(/\/+$/, '')}/item/${encodeURIComponent(itemId)}`;
            url.search = '';
            url.hash = '';
            return url.toString();
        } catch (_) {
            return '';
        }
    }

    buildHardcoverBookURL(record) {
        const bookId = String(record?.hardcover_book_id || '').trim();
        if (bookId) return `https://hardcover.app/book/${encodeURIComponent(bookId)}`;

        const slug = String(record?.hardcover_slug || '').trim();
        return slug ? `https://hardcover.app/books/${encodeURIComponent(slug)}` : '';
    }

    buildAudibleBookURL(asin) {
        const normalizedASIN = String(asin || '').trim();
        return normalizedASIN
            ? `https://www.audible.com/pd?asin=${encodeURIComponent(normalizedASIN)}`
            : '';
    }

    buildGoodreadsSearchURL(isbn) {
        const normalizedISBN = String(isbn || '').trim();
        return normalizedISBN
            ? `https://www.goodreads.com/search?q=${encodeURIComponent(normalizedISBN)}`
            : '';
    }

    formatSeries(series, seriesNumber) {
        const name = String(series || '').trim();
        if (!name) return '';
        const number = String(seriesNumber || '').trim().replace(/^#\s*/, '');
        return number ? `${name} #${number}` : name;
    }

    renderAudiobookshelfCover(record) {
        const coverURL = String(record?.cover_url || '').trim();
        const coverIsHTTP = /^https?:\/\//i.test(coverURL) && !coverURL.includes('|');
        const initialURL = coverIsHTTP ? coverURL : '/cover-placeholder.svg';
        const fallbacks = coverIsHTTP ? `${coverURL}|/cover-placeholder.svg` : '/cover-placeholder.svg';
        const title = String(record?.title || '').trim();
        return `<div class="audiobookshelf-cover">
            <img src="${this.escapeHtmlAttribute(initialURL)}"
                data-fallbacks="${this.escapeHtmlAttribute(fallbacks)}"
                data-fb-idx="0"
                alt="${this.escapeHtmlAttribute(`Audiobookshelf cover${title ? ` for ${title}` : ''}`)}"
                class="book-cover"
                loading="lazy"
                decoding="async"
                onerror="window.__absHandleImageError && window.__absHandleImageError(this)">
        </div>`;
    }

    syncReasonText(reason) {
        const known = {
            audible_import_available: 'No Hardcover match found. Import by Audible ASIN is available.'
        };
        return known[reason] || reason;
    }

    syncMatchMethodText(matchMethod, record = {}) {
        const value = String(matchMethod || '').trim().toLowerCase();
        const saved = value.startsWith('saved_');
        let method = saved ? value.slice(6) : value;
        const audiobook = String(record.format || '').trim().toLowerCase() === 'audiobook';
        const sourceASIN = this.editionSourceASIN(record);
        if (method === 'edition') {
            method = !audiobook && /^[a-z0-9]{10}$/i.test(sourceASIN) ? 'edition_asin' : 'isbn';
        }
        const known = {
            title_author: 'Title and author',
            audible_mapping: 'Audible ASIN',
            audible_asin: 'Audible ASIN',
            asin: audiobook ? 'Audible ASIN' : 'Edition ASIN',
            isbn: 'ISBN',
            isbn_10: 'ISBN',
            isbn_13: 'ISBN',
            edition_asin: 'Edition ASIN'
        };
        const label = Object.prototype.hasOwnProperty.call(known, method) ? known[method] : 'Unknown';
        const temporary = !saved && audiobook && (method === 'edition_asin' ||
            (['isbn', 'isbn_10', 'isbn_13'].includes(method) && sourceASIN !== ''));
        return temporary ? `${label} (temporary)` : label;
    }

    renderOutcomeRecord(record, audiobookshelfBaseURL = '') {
        const bookId = String(record.book_id || '');
        const title = this.escapeHtml(record.title || 'Unknown title');
        const audiobookshelfURL = this.buildAudiobookshelfItemURL(audiobookshelfBaseURL, bookId);
        const hardcoverURL = this.buildHardcoverBookURL(record);
        const asin = String(record.asin || '').trim();
        const isbn = String(record.isbn || '').trim();
        const format = String(record.format || '').trim();
        const matchMethod = record.match_method || (['synced', 'already_current'].includes(record.outcome) ? 'unknown' : '');
        const series = this.formatSeries(record.series, record.series_number);
        const audibleURL = record.outcome === 'needs_review'
            ? this.buildAudibleBookURL(asin)
            : '';
        const goodreadsURL = record.outcome === 'needs_review'
            ? this.buildGoodreadsSearchURL(isbn)
            : '';
        const editionActionsHTML = this.renderEditionActions(record);
        const titleHTML = audiobookshelfURL
            ? `<a class="book-title-link" href="${this.escapeHtmlAttribute(audiobookshelfURL)}" target="_blank" rel="noopener noreferrer" title="Open in Audiobookshelf">${title} <span class="external-link-mark" aria-hidden="true">↗</span></a>`
            : title;
        const hardcoverLink = record.outcome !== 'needs_review' && hardcoverURL
            ? `<a class="book-service-link hardcover" href="${this.escapeHtmlAttribute(hardcoverURL)}" target="_blank" rel="noopener noreferrer" title="Open on Hardcover">Hardcover <span class="external-link-mark" aria-hidden="true">↗</span></a>`
            : '';
        const asinHTML = asin
            ? `<span><strong>ASIN:</strong> ${audibleURL
                ? `<a href="${this.escapeHtmlAttribute(audibleURL)}" target="_blank" rel="noopener noreferrer" title="Open on Audible">${this.escapeHtml(asin)} <span class="external-link-mark" aria-hidden="true">↗</span></a>`
                : this.escapeHtml(asin)}</span>`
            : '';
        const isbnHTML = isbn
            ? `<span><strong>ISBN:</strong> ${goodreadsURL
                ? `<a href="${this.escapeHtmlAttribute(goodreadsURL)}" target="_blank" rel="noopener noreferrer" title="Search on Goodreads">${this.escapeHtml(isbn)} <span class="external-link-mark" aria-hidden="true">↗</span></a>`
                : this.escapeHtml(isbn)}</span>`
            : '';
        return `<article class="book-item" data-book-id="${this.escapeHtmlAttribute(bookId)}">
            <div class="book-item-content">
                ${this.renderAudiobookshelfCover(record)}
                <div class="book-item-details">
                    <div class="book-heading">
                        <div class="book-title">${titleHTML}</div>
                        ${hardcoverLink ? `<div class="book-service-links">${hardcoverLink}</div>` : ''}
                    </div>
                    ${record.author ? `<div><strong>Author:</strong> ${this.escapeHtml(record.author)}</div>` : ''}
                    <div class="book-meta">${asinHTML}${isbnHTML}${series ? `<span><strong>Series:</strong> ${this.escapeHtml(series)}</span>` : ''}${format ? `<span><strong>Format:</strong> ${this.escapeHtml(format)}</span>` : ''}</div>
                    ${matchMethod ? `<div class="book-meta"><span><strong>Match method:</strong> ${this.escapeHtml(this.syncMatchMethodText(matchMethod, record))}</span></div>` : ''}
                    ${record.outcome === 'needs_review' && !this.isAudibleImportRecord(record) ? this.renderHardcoverCandidate(record, editionActionsHTML) : editionActionsHTML}
                    ${record.reason ? `<div class="book-reason"><strong>Reason:</strong> ${this.escapeHtml(this.syncReasonText(record.reason))}</div>` : ''}
                    ${record.error ? `<div class="book-error"><strong>Error:</strong> ${this.escapeHtml(record.error)}</div>` : ''}
                </div>
            </div>
        </article>`;
    }

    // ---- Edition creation and forget-match (Sync Status details) ----

    profileIsSyncing(profileId) {
        return this.isActiveRunPhase(this.statusPhase(this.statuses[profileId]));
    }

    isMatchedRecord(record) {
        return ['synced', 'already_current', 'skipped', 'would_sync'].includes(record?.outcome)
            && Boolean(String(record.hardcover_book_id || '').trim());
    }

    isAudibleImportRecord(record) {
        return (record?.outcome === 'needs_review' && record?.reason === 'audible_import_available')
            || this.audiobookIdentifierFallbackActionEligible(record);
    }

    editionSourceASIN(record) {
        const preferred = String(record?.source_asin || '').trim();
        return preferred || String(record?.asin || '').trim();
    }

    audiobookIdentifierFallbackActionEligible(record) {
        return ['edition_asin', 'isbn'].includes(record?.match_method)
            && String(record.format || '').trim().toLowerCase() === 'audiobook'
            && ['synced', 'already_current', 'skipped'].includes(record.outcome)
            && /^[a-z0-9]{10}$/i.test(this.editionSourceASIN(record));
    }

    // Returns null when the create action applies, or a reason it does not.
    editionCreateIneligibleReason(record, runContext) {
        const identifierFallback = this.audiobookIdentifierFallbackActionEligible(record);
        if (!record || (record.outcome !== 'needs_review' && !identifierFallback)) return 'Only needs-review items or eligible audiobook fallback matches can be resolved here.';
        if (!runContext || !['completed', 'canceled'].includes(runContext.state)) return 'Wait for the run to complete.';
        if (identifierFallback) return null;
        const audibleImport = this.isAudibleImportRecord(record);
        if (audibleImport && !/^[a-z0-9]{10}$/i.test(this.editionSourceASIN(record))) return 'Audible import requires a valid 10-character ASIN from Audiobookshelf.';
        if (!audibleImport && !/^\d+$/.test(String(record.hardcover_book_id || '').trim())) return 'No Hardcover book was matched for this item.';
        if (!['audiobook', 'ebook'].includes(String(record.format || '').trim().toLowerCase())) return 'The reading format is unknown.';
        const sourceASIN = this.editionSourceASIN(record);
        const audioASINReason = this.audiobookSourceASINIneligibleReason(record.format, sourceASIN, record.isbn);
        if (audioASINReason) return audioASINReason;
        if (!sourceASIN && !String(record.isbn || '').trim()) return 'The item needs an ASIN or ISBN.';
        return null;
    }

    audiobookSourceASINIneligibleReason(format, asin, isbn) {
        if (String(format || '').trim().toLowerCase() !== 'audiobook') return '';
        if (/^[a-z0-9]{10}$/i.test(String(asin || '').trim())) return '';
        if (this.sourceISBNIsShapeValid(isbn)) return '';
        return 'Audiobook edition creation requires a valid ASIN or ISBN from Audiobookshelf.';
    }

    sourceISBNIsShapeValid(isbn) {
        return /^(?:[0-9]{9}[0-9Xx]|[0-9]{13})$/.test(String(isbn || '').replace(/[\s\-_.\u2010-\u2015]/g, ''));
    }

    renderEditionActions(record) {
        const open = this.openSummary;
        if (!open || this.isViewer()) return '';
        if (open.runContext?.editionActionsUnavailable) return '';
        const profileId = open.profileId;
        const syncing = this.profileIsSyncing(profileId);
        if (record.outcome === 'needs_review') {
            return `<div class="edition-actions">${this.renderAddEditionAction(record, open)}</div>`;
        }
        if (this.isMatchedRecord(record)) {
            const syncingNote = 'A sync is running for this profile; this action will be available again when it finishes.';
            const fallbackEligible = this.audiobookIdentifierFallbackActionEligible(record);
            return `<div class="edition-actions">
                <div class="book-meta"><span><strong>Hardcover target:</strong> book ${this.escapeHtml(record.hardcover_book_id)}${record.edition_id ? `, edition ${this.escapeHtml(record.edition_id)}` : ''}</span></div>
                ${fallbackEligible ? this.renderAddEditionAction(record, open) : ''}
                <button type="button" class="book-service-link edition-action-pill" data-edition-action="forget" ${syncing ? `disabled title="${this.escapeHtmlAttribute(syncingNote)}"` : ''}>Forget match</button>
            </div>`;
        }
        return '';
    }

    renderAddEditionAction(record, open) {
        if (record.edition_added === true || open.addedEditionBookIds?.has(String(record.book_id))) {
            return '<span class="edition-added" role="status">Hardcover Edition Added</span>';
        }
        const recovery = this.editionRequestState(record, open);
        if (recovery) {
            return `<button type="button" class="book-service-link edition-action-pill" data-edition-action="add">${this.escapeHtml(this.editionRequestLabel(recovery))}</button>`;
        }
        const disabledReason = this.editionActionDisabledReason(record, open);
        const label = this.audiobookIdentifierFallbackActionEligible(record) ? 'Import Audible edition' : 'Add edition';
        return `<button type="button" class="book-service-link edition-action-pill" data-edition-action="add" ${disabledReason ? `disabled title="${this.escapeHtmlAttribute(disabledReason)}"` : ''}>${label}</button>`;
    }

    editionActionDisabledReason(record, open) {
        if (this.profileIsSyncing(open.profileId)) return 'A sync is running for this profile; this action will be available again when it finishes.';
        const ineligible = this.editionCreateIneligibleReason(record, open.runContext);
        if (ineligible) return ineligible;
        if (open.runContext?.dryRun || open.editionCapability?.dry_run) return 'This profile is in dry run: no edition can be created.';
        if (open.editionCapabilityRefreshing) return 'Checking whether this profile can add this edition.';
        if (!open.editionCapabilityLoaded) return 'Checking whether this profile can add this edition.';
        const gate = this.editionCapabilityGate(open.editionCapability, record.format, this.editionSourceASIN(record));
        return gate.blocked ? gate.reason : '';
    }

    apiErrorMessage(data, fallback) {
        const error = data?.error;
        if (typeof error === 'string' && error) return error;
        if (error && typeof error.message === 'string') return error.message;
        return fallback;
    }

    // Milliseconds to wait for a Retry-After header (delta-seconds or an HTTP
    // date). Older servers omit it, so fall back to a short fixed wait.
    retryAfterMs(headerValue, now = Date.now()) {
        const fallback = 2000;
        const raw = String(headerValue ?? '').trim();
        if (!raw) return fallback;
        if (/^\d+$/.test(raw)) return Math.min(Number(raw), 300) * 1000;
        const date = Date.parse(raw);
        if (Number.isNaN(date)) return fallback;
        return Math.min(Math.max(date - now, 0), 300000);
    }

    startEditionPostRetryWait(dialog, response) {
        dialog.retryAt = Date.now() + this.retryAfterMs(response.headers?.get?.('Retry-After'));
        if (dialog.timer) clearInterval(dialog.timer);
        dialog.timer = setInterval(() => {
            if (this.editionDialog !== dialog) {
                clearInterval(dialog.timer);
                dialog.timer = null;
                return;
            }
            const waitMs = Math.max(0, dialog.retryAt - Date.now());
            if (waitMs === 0) {
                clearInterval(dialog.timer);
                dialog.timer = null;
                // Preserve any ebook edits made while waiting before replacing controls.
                if (dialog.outcome === 'not_submitted' && dialog.draft) this.readEditionFormFields();
                this.showEditionDialog();
                return;
            }
            const buttons = document.getElementById('edition-modal-content')?.querySelectorAll?.(
                '[data-edition-dialog="retry-create"], [data-edition-dialog="check-import"]'
            ) || [];
            for (const button of buttons) {
                button.textContent = `Retry in ${Math.ceil(waitMs / 1000)}s`;
                button.disabled = true;
            }
        }, 1000);
    }

    // Known API codes for capability reason/warning are machine-readable
    // (see docs/openapi.yaml); translate the ones we recognize into text and
    // fall back to whatever the server sent for anything new.
    capabilityReasonText(code) {
        const known = {
            hardcover_token_missing: 'This profile has no Hardcover token configured, so it cannot write to Hardcover.',
            insufficient_scope: "This profile's Hardcover token does not have permission for this action."
        };
        return known[code] || code;
    }

    // Applies capability evidence for the record's format.
    editionCapabilityGate(capability, format, asin) {
        if (!capability) return { blocked: false };
        const status = String(format).toLowerCase() === 'ebook' ? capability.ebook
            : /^[a-z0-9]{10}$/i.test(String(asin || '').trim()) ? capability.audiobook
            : (capability.audiobook_isbn || capability.ebook);
        if (!status) return { blocked: false };
        if (status.status === 'denied' || status.can_attempt === false) {
            return { blocked: true, reason: status.reason ? this.capabilityReasonText(status.reason) : 'The Hardcover token is not permitted to add this edition.' };
        }
        return { blocked: false };
    }

    closeEditionDialog(force = false) {
        const dialog = this.editionDialog;
        if (!force && dialog?.mode === 'create' && dialog.busy) return false;
        dialog?.controller?.abort();
        if (dialog?.timer) clearInterval(dialog.timer);
        this.editionDialog = null;
        const modal = document.getElementById('edition-modal');
        const content = document.getElementById('edition-modal-content');
        if (content) content.replaceChildren();
        if (modal) modal.style.display = 'none';
        const opener = this.editionDialogOpener;
        this.editionDialogOpener = null;
        if (!force && opener?.isConnected) opener.focus?.({ preventScroll: true });
        return true;
    }

    editionDialogFocusables() {
        const content = document.getElementById('edition-modal-content');
        const controls = content?.querySelectorAll?.('a[href], button, input, select, textarea, summary, [tabindex]') || [];
        return [...controls].filter(control => control.tabIndex >= 0 && !control.disabled && !control.hidden);
    }

    // Escape closes the dialog (closeEditionDialog refuses while a create is
    // in flight) and Tab wraps inside it so focus cannot reach the page behind.
    handleEditionDialogKeydown(event) {
        if (!this.editionDialog) return;
        if (event.key === 'Escape') {
            event.preventDefault?.();
            this.closeEditionDialog();
            return;
        }
        if (event.key !== 'Tab') return;
        const focusables = this.editionDialogFocusables();
        if (focusables.length === 0) {
            event.preventDefault?.();
            return;
        }
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        const active = document.activeElement;
        if (event.shiftKey && (active === first || !focusables.includes(active))) {
            event.preventDefault?.();
            last.focus();
        } else if (!event.shiftKey && (active === last || !focusables.includes(active))) {
            event.preventDefault?.();
            first.focus();
        }
    }

    showEditionDialog() {
        const modal = document.getElementById('edition-modal');
        const content = document.getElementById('edition-modal-content');
        if (!modal || !content || !this.editionDialog) return;
        const scrollTop = content.querySelector?.('.edition-dialog-body')?.scrollTop || 0;
        if (modal.style.display !== 'block') this.editionDialogOpener = document.activeElement || null;
        content.innerHTML = this.renderEditionDialog(this.editionDialog);
        modal.style.display = 'block';
        const body = content.querySelector?.('.edition-dialog-body');
        if (body) body.scrollTop = scrollTop;
        // Re-rendering replaces the controls, so put focus back inside the dialog.
        if (!content.contains?.(document.activeElement)) {
            (this.editionDialogFocusables()[0] || body)?.focus?.({ preventScroll: true });
        }
    }

    async openEditionDialog(bookId) {
        if (this.editionDialog?.mode === 'create' && this.editionDialog.busy) return;
        const open = this.openSummary;
        const record = open?.records?.get(String(bookId));
        if (!open || !record || this.isViewer() || open.runContext?.editionActionsUnavailable) return;
        if (record.edition_added === true) return;
        const recovery = this.editionRequestState(record, open);
        if (!recovery) {
            if (open.addedEditionBookIds?.has(String(bookId))) return;
            if (this.editionCreateIneligibleReason(record, open.runContext)) return;
            if (this.profileIsSyncing(open.profileId)) return;
            if (!open.editionCapabilityLoaded) return;
            if (this.editionCapabilityGate(open.editionCapability, record.format, this.editionSourceASIN(record)).blocked) return;
        }
        this.closeEditionDialog();
        this.editionDialog = {
            mode: 'create', profileId: open.profileId, runId: open.runContext.runId,
            runDryRun: open.runContext.dryRun, record, draft: null, capability: null,
            loading: true, busy: false, error: '', retryAt: 0, result: null,
            audibleImport: this.isAudibleImportRecord(record), audibleIdentifier: ''
        };
        if (recovery) {
            Object.assign(this.editionDialog, {
                draft: recovery.draft || null, loading: false, outcome: recovery.outcome || 'unconfirmed',
                recovery: recovery.recovery, submittedBody: recovery.submittedBody,
                recoveryTitle: recovery.title || record.title,
                recoveryBookId: recovery.recoveryBookId || recovery.recovery?.hardcoverBookId,
                error: recovery.error || '', transportError: recovery.transportError || '',
                errorHttpStatus: recovery.errorHttpStatus || 0, errorCode: recovery.errorCode || '',
                recoveryHttpStatus: recovery.recoveryHttpStatus || 0, recoveryErrorCode: recovery.recoveryErrorCode || '',
                editionProblem: recovery.editionProblem || null, retryCreate: recovery.outcome === 'not_submitted',
                fieldValues: recovery.fieldValues || {}
            });
            if (recovery.outcome === 'not_submitted' && !recovery.draft) {
                const restoredDialog = this.editionDialog;
                const submittedIdentifier = recovery.submittedBody?.audible_identifier;
                if (this.isAudibleImportDialog(restoredDialog) && typeof submittedIdentifier === 'string') {
                    // Re-preview the saved request exactly; the server validates its region.
                    restoredDialog.audibleIdentifier = submittedIdentifier;
                }
                await this.loadEditionDraft();
                if (this.editionDialog !== restoredDialog) return;
                restoredDialog.error = recovery.error || '';
            }
            this.showEditionDialog();
            return;
        }
        this.showEditionDialog();
        await this.loadEditionDraft();
    }

    async loadEditionDraft() {
        const dialog = this.editionDialog;
        if (!dialog || dialog.mode !== 'create' || dialog.busy) return;
        if (dialog.retryAt && Date.now() < dialog.retryAt) return;
        dialog.loading = true;
        dialog.error = '';
        dialog.retryAt = 0;
        if (this.isAudibleImportDialog(dialog)) dialog.draft = null;
        if (dialog.timer) { clearInterval(dialog.timer); dialog.timer = null; }
        dialog.controller?.abort();
        const controller = typeof AbortController === 'undefined' ? null : new AbortController();
        dialog.controller = controller;
        this.showEditionDialog();
        const base = this.profileUrl(dialog.profileId);
        // The server allows up to 25s for region/Audnexus discovery on this
        // endpoint (defaultEditionDraftRequestTimeout); give it enough room.
        const options = { credentials: 'include', timeoutMs: 30000, ...(controller ? { signal: controller.signal } : {}) };
        const draftURL = `${base}/edition-drafts/source/${encodeURIComponent(dialog.record.book_id)}${this.isAudibleImportDialog(dialog) && dialog.audibleIdentifier ? `?audible_identifier=${encodeURIComponent(dialog.audibleIdentifier)}` : ''}`;
        try {
            const [draftResult, capabilityResult] = await Promise.all([
                this.fetchJsonWithTimeout(draftURL, options),
                this.fetchJsonWithTimeout(`${base}/edition-capability`, options).catch(error => {
                    if (error.name === 'AbortError') throw error;
                    return null;
                })
            ]);
            if (this.editionDialog !== dialog) return;
            const { response, data } = draftResult;
            if (response.status === 401 || response.status === 403) {
                this.closeEditionDialog();
                this.handleAuthExpiry();
                return;
            }
            dialog.capability = capabilityResult && capabilityResult.response.ok && capabilityResult.data?.success
                ? capabilityResult.data.data : null;
            if (response.status === 429) {
                const wait = this.retryAfterMs(response.headers?.get?.('Retry-After'));
                dialog.retryAt = Date.now() + wait;
                dialog.error = this.apiErrorMessage(data, 'The edition service is busy.');
                dialog.timer = setInterval(() => {
                    if (this.editionDialog !== dialog) { clearInterval(dialog.timer); return; }
                    const waitMs = Math.max(0, dialog.retryAt - Date.now());
                    const retryButton = document.getElementById('edition-modal-content')
                        ?.querySelector?.('[data-edition-dialog="retry"]');
                    if (retryButton) {
                        retryButton.textContent = waitMs > 0
                            ? `Retry in ${Math.ceil(waitMs / 1000)}s`
                            : this.isAudibleImportDialog(dialog) ? 'Retry preview' : dialog.draft ? 'Refresh preview' : 'Retry';
                        retryButton.disabled = waitMs > 0 || dialog.busy;
                    }
                    if (waitMs === 0) { clearInterval(dialog.timer); dialog.timer = null; }
                }, 1000);
            } else if (!response.ok || !data?.success) {
                dialog.error = this.apiErrorMessage(data, `The edition preview failed (${response.status}).`);
            } else {
                dialog.draft = data.data;
            }
        } catch (error) {
            if (error.name === 'AbortError' || this.editionDialog !== dialog) return;
            dialog.error = `The edition preview could not be loaded: ${error.message}`;
        }
        dialog.loading = false;
        this.showEditionDialog();
    }

    renderDraftField(name, label, value, dialog) {
        const original = value || '';
        const current = dialog.fieldValues?.[name] ?? original;
        return `<label class="edition-field"><span>${this.escapeHtml(label)}</span><input type="text" name="${name}" value="${this.escapeHtmlAttribute(current)}" data-original="${this.escapeHtmlAttribute(original)}" autocomplete="off"></label>`;
    }

    renderEditionDialog(dialog) {
        const record = dialog.record;
        const title = dialog.mode === 'forget' ? 'Forget saved match' : 'Add edition to Hardcover';
        if (this.editionActionsUnavailableForDialog(dialog)) {
            const closeDisabled = dialog.busy ? ' disabled' : '';
            return `<div class="modal-header"><h3>${title}</h3><button type="button" class="modal-close" data-edition-dialog="close" aria-label="Close"${closeDisabled}>&times;</button></div>
                <div class="edition-dialog-body" role="dialog" aria-modal="true" tabindex="-1" aria-label="${this.escapeHtmlAttribute(title)}">
                    <p class="edition-warning" role="alert">Edition actions are unavailable because saved sync state could not be read. Edition actions are disabled for this run; inspect Hardcover manually.</p>
                    ${dialog.busy ? '<p role="status">The request already in progress will finish safely.</p>' : '<button type="button" class="btn btn-secondary" data-edition-dialog="close">Close</button>'}
                </div>`;
        }
        let body;
        let showSubject = true;
        if (dialog.mode === 'forget') {
            body = this.renderForgetBody(dialog);
        } else if (dialog.result) {
            body = this.renderCreateResult(dialog.result);
        } else if (dialog.outcome === 'failed') {
            body = dialog.editionProblem ? this.renderEditionReport(dialog)
                : `<div class="edition-error" role="alert"><strong>Hardcover edition request failed</strong><p>${this.escapeHtml(dialog.error || 'Hardcover confirmed that this request failed. Inspect Hardcover and run a new sync before taking further action.')}</p>${this.renderEditionTechnicalDetails(dialog)}</div><div class="form-actions edition-create-actions">${this.renderOpenHardcoverLink(dialog)}<button type="button" class="btn btn-warning" data-edition-dialog="close">Close</button></div>`;
        } else if (dialog.outcome === 'unconfirmed') {
            body = this.renderEditionImportUnconfirmed(dialog);
        } else {
            body = this.renderCreateBody(dialog);
            // The loaded draft renders its own Audiobookshelf section with
            // the cover and title/author, so skip the generic subject line.
            showSubject = dialog.loading || !dialog.draft;
        }
        const subjectHtml = showSubject ? `<div class="edition-dialog-subject">
                    ${this.renderAudiobookshelfCover(record)}
                    <p><strong>${this.escapeHtml(record.title || 'Unknown title')}</strong>${record.author ? ` by ${this.escapeHtml(record.author)}` : ''}</p>
                </div>` : '';
        const closeDisabled = dialog.mode === 'create' && dialog.busy ? ' disabled' : '';
        return `<div class="modal-header"><h3>${title}</h3><button type="button" class="modal-close" data-edition-dialog="close" aria-label="Close"${closeDisabled}>&times;</button></div>
            <div class="edition-dialog-body" role="dialog" aria-modal="true" tabindex="-1" aria-label="${this.escapeHtmlAttribute(title)}">
                ${subjectHtml}
                ${body}
            </div>`;
    }

    editionActionsUnavailableForDialog(dialog) {
        if (dialog?.editionActionsUnavailable) return true;
        const open = this.openSummary;
        return open?.profileId === dialog?.profileId
            && String(open.runContext?.runId) === String(dialog?.runId)
            && open.runContext?.editionActionsUnavailable === true;
    }

    renderWarnings(draft) {
        return (draft.warnings || []).map(warning =>
            `<div class="edition-warning" data-warning="${this.escapeHtmlAttribute(warning.code)}">${this.escapeHtml(warning.message)}</div>`).join('');
    }

    renderAudibleImportWarnings(draft) {
        return (draft.warnings || [])
            .filter(warning => draft.audnexus_record || ![
                'language_defaults_to_english', 'audnex_lookup_failed', 'audnex_temporarily_unavailable'
            ].includes(warning.code))
            .map(warning => `<div class="edition-warning" data-warning="${this.escapeHtmlAttribute(warning.code)}">${this.escapeHtml(warning.message)}</div>`)
            .join('');
    }

    renderAudiobookMetadataPreview(preview) {
        if (!preview) return '';
        const fields = [
            ['Title', preview.title], ['Subtitle', preview.subtitle], ['Author', preview.author],
            ['Narrator', preview.narrator], ['Publisher', preview.publisher], ['Language', preview.language],
            ['Release date', preview.release_date], ['Edition format', preview.edition_format],
            ['Edition information', preview.edition_information], ['ISBN-10', preview.isbn_10],
            ['ISBN-13', preview.isbn_13]
        ].filter(([, value]) => String(value || '').trim());
        const audioSeconds = Number(preview.audio_seconds);
        if (Number.isFinite(audioSeconds) && audioSeconds > 0) {
            const hours = Math.floor(audioSeconds / 3600);
            const minutes = Math.floor((audioSeconds % 3600) / 60);
            const seconds = Math.floor(audioSeconds % 60);
            const duration = [hours && `${hours} hr`, minutes && `${minutes} min`, !hours && !minutes && `${seconds} sec`]
                .filter(Boolean).join(' ');
            fields.push(['Audio length', duration]);
        }
        if (!fields.length) return '';
        return `<details class="edition-source-section edition-audiobook-preview">
            <summary>Audiobookshelf audiobook details <span class="edition-note">(read-only source metadata)</span></summary>
            <div class="book-meta edition-preview">${fields.map(([label, value]) =>
                `<span><strong>${this.escapeHtml(label)}:</strong> ${this.escapeHtml(value)}</span>`).join('')}</div>
        </details>`;
    }

    renderCreateBody(dialog) {
        if (this.isAudibleImportDialog(dialog)) return this.renderAudibleImportBody(dialog);
        const record = dialog.record;
        const errorHtml = dialog.error ? `<div class="edition-error" role="alert">${this.escapeHtml(dialog.error)}${this.renderEditionTechnicalDetails(dialog)}</div>` : '';
        const waitMs = dialog.retryAt ? Math.max(0, dialog.retryAt - Date.now()) : 0;
        const waiting = waitMs > 0;
        const retryLabel = waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : 'Retry';
        if (dialog.loading) return '<p role="status">Loading edition preview…</p>';
        const closeButton = `<button type="button" class="btn btn-warning" data-edition-dialog="close" ${dialog.busy ? 'disabled' : ''}>Cancel</button>`;
        if (dialog.outcome === 'created' || dialog.outcome === 'transport_unknown') {
            const openLink = this.renderOpenHardcoverLink(dialog);
            const created = dialog.outcome === 'created';
            const title = created ? 'Edition created; match not saved.' : 'The import result is unknown.';
            const description = created ? dialog.error : (dialog.transportError || 'The server returned no usable confirmation. The import may still have been submitted; check Hardcover before trying again.');
            const technicalDialog = created ? dialog : { ...dialog, recoveryHttpStatus: dialog.errorHttpStatus };
            const recoveryAction = created && dialog.recovery?.recoveryToken
                ? `<button type="button" class="btn btn-primary" data-edition-dialog="check-import" ${dialog.busy || waiting ? 'disabled' : ''}>${waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : dialog.busy ? 'Saving…' : 'Save match'}</button>` : '';
            return `<div class="edition-warning" role="alert"><strong>${title}</strong><p>${this.escapeHtml(description)}</p>${this.renderEditionTechnicalDetails(technicalDialog)}</div><div class="form-actions edition-create-actions">${recoveryAction}${openLink}${closeButton}</div>${dialog.checkError ? `<div class="edition-error" role="alert">${this.escapeHtml(dialog.checkError)}</div>` : ''}`;
        }
        if (!dialog.draft) {
            return `${errorHtml}<div class="form-actions edition-create-actions"><button type="button" class="btn btn-secondary" data-edition-dialog="retry" ${waiting ? 'disabled' : ''}>${retryLabel}</button>${closeButton}</div>`;
        }
        const draft = dialog.draft;
        const isEbook = draft.reading_format === 'ebook';
        const gate = this.editionCapabilityGate(dialog.capability, draft.reading_format || record.format, draft.source_identifiers?.asin);
        const dryRun = Boolean(draft.dry_run || dialog.capability?.dry_run || dialog.runDryRun);
        const syncing = this.profileIsSyncing(dialog.profileId);
        const ids = draft.source_identifiers || {};
        const audioASINReason = this.audiobookSourceASINIneligibleReason(draft.reading_format, ids.asin, ids.isbn);
        const isbn = String(ids.isbn || '').trim();
        const series = this.formatSeries(record.series, record.series_number);
        const sourceHtml = `<section class="hardcover-candidate" aria-label="From Audiobookshelf">
            <h4>From Audiobookshelf</h4>
            <div class="hardcover-candidate-content">
                <div class="hardcover-candidate-cover">${this.renderAudiobookshelfCover(record)}</div>
                <div class="hardcover-candidate-details">
                    <div class="book-meta">
                        <span><strong>Title:</strong> ${this.escapeHtml(record.title || 'Unknown title')}</span>
                        ${record.author ? `<span><strong>Author:</strong> ${this.escapeHtml(record.author)}</span>` : ''}
                        <span><strong>ASIN (source identifier):</strong> ${this.escapeHtml(ids.asin || 'none')}</span>
                        ${isbn ? `<span><strong>ISBN:</strong> ${this.escapeHtml(isbn)}</span>` : ''}
                        ${series ? `<span><strong>Series:</strong> ${this.escapeHtml(series)}</span>` : ''}
                        <span><strong>Format:</strong> ${this.escapeHtml(draft.reading_format || '')}</span>
                    </div>
                </div>
            </div>
        </section>`;
        const hardcoverTargetHtml = this.renderHardcoverCandidate(record);
        let regionHtml = '';
        let editHtml = '';
        let audnexHtml = '';
        if (isEbook) {
            const c = draft.ebook_candidate || {};
            editHtml = `<fieldset class="edition-fields"><legend>Edition details (from Audiobookshelf — correct before creating)</legend>
                ${this.renderDraftField('title', 'Title', c.title, dialog)}
                ${this.renderDraftField('subtitle', 'Subtitle', c.subtitle, dialog)}
                ${this.renderDraftField('asin', 'ASIN', c.asin, dialog)}
                ${this.renderDraftField('isbn_10', 'ISBN-10', c.isbn_10, dialog)}
                ${this.renderDraftField('isbn_13', 'ISBN-13', c.isbn_13, dialog)}
                ${this.renderDraftField('release_date', 'Release date', c.release_date, dialog)}
                ${this.renderDraftField('edition_format', 'Edition format', c.edition_format, dialog)}
            </fieldset>`;
        } else {
            const status = draft.region_status || '';
            const confirmed = status === 'confirmed' && draft.confirmed_region;
            if (!/^[a-z0-9]{10}$/i.test(String(ids.asin || '').trim())) {
                regionHtml = this.sourceISBNIsShapeValid(ids.isbn)
                    ? '<div class="edition-region review">This audiobook will be added using its Audiobookshelf ISBN. Verify the source metadata before adding the edition.</div>'
                    : '<div class="edition-region review">This audiobook has no usable source ASIN or ISBN. Add a valid identifier before creating the edition.</div>';
            } else if (confirmed) {
                regionHtml = '<div class="edition-region confirmed">Audible region confirmed automatically.</div>';
            } else if (status === 'temporarily_unavailable') {
                regionHtml = '<div class="edition-region review">Region lookup is temporarily unavailable. Refresh the preview to try again, or add the edition and the app will retry region discovery first. The import proceeds only if a region is confirmed.</div>';
            } else if (status === 'unknown') {
                regionHtml = '<div class="edition-region review">The Audible region could not be confirmed yet. The app will retry region discovery during creation; the import proceeds only if a region is confirmed.</div>';
            } else {
                regionHtml = '<div class="edition-region review">No regional Audible identifier is available yet. The app will retry region discovery during creation; the import proceeds only if a region is confirmed.</div>';
            }
            const audnexus = draft.audnexus_details;
            if (audnexus) {
                audnexHtml = `<details class="edition-source-section edition-audnex-preview">
                    <summary>Audnexus details <span class="edition-note">(helps to verify the match)</span></summary>
                    <div class="book-meta edition-preview">
                        <span><strong>Title:</strong> ${this.escapeHtml(audnexus.title)}</span>
                        ${audnexus.author ? `<span><strong>Author:</strong> ${this.escapeHtml(audnexus.author)}</span>` : ''}
                        ${audnexus.narrator ? `<span><strong>Narrator:</strong> ${this.escapeHtml(audnexus.narrator)}</span>` : ''}
                        ${audnexus.release_date ? `<span><strong>Release date:</strong> ${this.escapeHtml(audnexus.release_date)}</span>` : ''}
                        ${audnexus.format_type ? `<span><strong>Format type:</strong> ${this.escapeHtml(audnexus.format_type)}</span>` : ''}
                    </div>
                </details>`;
            }
        }
        const blockers = [];
        if (!draft.eligible) blockers.push(draft.ineligible_reason || 'This item is not eligible for edition creation.');
        if (audioASINReason) blockers.push(audioASINReason);
        if (gate.blocked) blockers.push(gate.reason);
        if (dryRun) blockers.push('This profile is in dry run: no edition can be created and no resync is offered.');
        if (syncing) blockers.push('A sync is running for this profile; try again when it finishes.');
        if (dialog.outcome === 'failed') blockers.push('Hardcover returned a failed result after receiving the import. Another create is disabled to avoid submitting it again.');
        const canConfirm = blockers.length === 0 && !waiting;
        const audiobookMetadataHtml = !isEbook && !/^[a-z0-9]{10}$/i.test(String(ids.asin || '').trim())
            ? this.renderAudiobookMetadataPreview(draft.metadata_preview) : '';
        return `${dryRun ? '<div class="edition-dry-run">Dry run</div>' : ''}
            ${sourceHtml}${audiobookMetadataHtml}${hardcoverTargetHtml}${audnexHtml}${regionHtml}
            ${this.renderWarnings(draft)}
            <form class="edition-form" onsubmit="return false">${editHtml}</form>
            ${blockers.map(text => `<div class="edition-error" data-blocker>${this.escapeHtml(text)}</div>`).join('')}
            ${errorHtml}
            <div class="form-actions edition-create-actions">
                ${dialog.retryCreate ? `<button type="button" class="btn btn-primary" data-edition-dialog="retry-create" ${canConfirm && !dialog.busy ? '' : 'disabled'}>${waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : 'Retry add edition'}</button>` : `<button type="button" class="btn btn-primary" data-edition-dialog="confirm-create" ${canConfirm && !dialog.busy && dialog.outcome !== 'failed' ? '' : 'disabled'}>${dialog.busy ? 'Creating…' : 'Add edition'}</button>`}
                <button type="button" class="btn btn-secondary" data-edition-dialog="retry" title="Reload this preview and retry the region/candidate lookup — useful after a temporary lookup failure or if the source metadata changed." ${waiting || dialog.busy ? 'disabled' : ''}>${waiting ? retryLabel : 'Refresh preview'}</button>
                ${closeButton}
            </div>`;
    }

    isAudibleImportDialog(dialog) {
        return Boolean(dialog?.audibleImport || this.isAudibleImportRecord(dialog?.record));
    }

    displayedAudibleIdentifier(draft) {
        if (draft?.region_status !== 'confirmed' || !draft.confirmed_region) return '';
        const candidate = draft.audible_identifier_candidate || {};
        const asin = String(candidate.asin || '').trim();
        return asin ? `${asin}:${String(draft.confirmed_region).trim().toLowerCase()}` : '';
    }

    audibleImportComparisonRows(draft) {
        const abs = draft?.source_metadata_preview || draft?.metadata_preview || {};
        const audible = draft?.audnexus_record || {};
        const comparison = draft?.audnexus_comparison || {};
        const joined = values => Array.isArray(values) ? values.filter(value => String(value || '').trim()).join(', ') : '';
        const rows = [
            ['title', 'Title', abs.title, audible.title],
            ['subtitle', 'Subtitle', abs.subtitle, audible.subtitle],
            ['authors', 'Authors', abs.author, joined(audible.authors)],
            ['narrators', 'Narrators', abs.narrator, joined(audible.narrators)],
            ['series', 'Series', abs.series, joined(audible.series)],
            ['series_position', 'Series position', abs.series_position, audible.series_position],
            ['publisher', 'Publisher', abs.publisher, audible.publisher],
            ['release_date', 'Release date', abs.release_date, audible.release_date],
            ['runtime', 'Runtime', Number(abs.audio_seconds) > 0 ? `${Math.round(Number(abs.audio_seconds))} seconds` : '', Number(audible.runtime_seconds) > 0 ? `${Math.round(Number(audible.runtime_seconds))} seconds` : ''],
            ['language', 'Language', abs.language, audible.language]
        ];
        const hasSeriesValues = [abs.series, audible.series, abs.series_position, audible.series_position]
            .some(value => value !== null && value !== undefined && String(value).trim() !== '');
        const hasSubtitleValues = [abs.subtitle, audible.subtitle]
            .some(value => value !== null && value !== undefined && String(value).trim() !== '');
        return rows.filter(([key]) => {
            if (key === 'subtitle') return hasSubtitleValues;
            if (key === 'series' || key === 'series_position') return hasSeriesValues;
            return true;
        }).map(([key, label, absValue, audnexusValue]) => {
            const status = ['match', 'differs', 'missing'].includes(comparison[key])
                ? comparison[key] : '';
            const display = value => String(value ?? '').trim() || '—';
            const statusLabel = status === 'differs' ? 'Different' : status === 'match' ? 'Match' : status === 'missing' ? 'Missing' : '';
            return `<div class="audible-comparison-row${status ? ` status-${status}` : ''}" data-comparison="${key}">
                <strong class="audible-comparison-label">${this.escapeHtml(label)}</strong>
                <span class="audible-comparison-abs"><span class="audible-comparison-source">Audiobookshelf</span>${this.escapeHtml(display(absValue))}</span>
                <span class="audible-comparison-audnexus"><span class="audible-comparison-source">Audnexus/Audible</span>${this.escapeHtml(display(audnexusValue))}</span>
                ${statusLabel ? `<span class="audible-comparison-status">${statusLabel}</span>` : ''}
            </div>`;
        }).join('');
    }

    audibleImportBlockers(dialog, draft) {
        const blockers = [];
        const gate = this.editionCapabilityGate(dialog.capability, 'audiobook', draft.audible_identifier_candidate?.asin);
        if (!draft.eligible) blockers.push(draft.ineligible_reason || 'This item is not eligible for Audible import.');
        if (draft.region_status !== 'confirmed' || !this.displayedAudibleIdentifier(draft) || !draft.audnexus_record) {
            blockers.push(draft.region_status === 'temporarily_unavailable'
                ? 'Audnexus is temporarily unavailable. Retry the preview before confirming this import.'
                : 'The regional Audnexus record must be confirmed by preview before importing.');
        }
        if (gate.blocked) blockers.push(gate.reason);
        if (Boolean(draft.dry_run || dialog.capability?.dry_run || dialog.runDryRun)) blockers.push('This profile is in dry run: no edition can be created and no resync is offered.');
        if (this.profileIsSyncing(dialog.profileId)) blockers.push('A sync is running for this profile; try again when it finishes.');
        return blockers;
    }

    renderAudibleImportBody(dialog) {
        const draft = dialog.draft;
        const waitMs = dialog.retryAt ? Math.max(0, dialog.retryAt - Date.now()) : 0;
        const waiting = waitMs > 0;
        const closeButton = `<button type="button" class="btn btn-warning" data-edition-dialog="close" ${dialog.busy ? 'disabled' : ''}>Cancel</button>`;
        const errorHtml = dialog.error ? `<div class="edition-error" role="alert">${this.escapeHtml(dialog.error)}${this.renderEditionTechnicalDetails(dialog)}</div>` : '';
        if (dialog.loading) return '<p role="status">Loading Audible import preview…</p>';
        if (dialog.outcome === 'created' || dialog.outcome === 'transport_unknown') {
            const openLink = this.renderOpenHardcoverLink(dialog);
            const created = dialog.outcome === 'created';
            const title = created ? 'Edition created; match not saved.' : 'The import result is unknown.';
            const description = created ? dialog.error : (dialog.transportError || 'The server returned no usable confirmation. The import may still have been submitted; check Hardcover before trying again.');
            const technicalDialog = created ? dialog : { ...dialog, recoveryHttpStatus: dialog.errorHttpStatus };
            const recoveryAction = created && dialog.recovery?.recoveryToken
                ? `<button type="button" class="btn btn-primary" data-edition-dialog="check-import" ${dialog.busy || waiting ? 'disabled' : ''}>${waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : dialog.busy ? 'Saving…' : 'Save match'}</button>` : '';
            return `<div class="edition-warning" role="alert"><strong>${this.escapeHtml(title)}</strong><p>${this.escapeHtml(description)}</p>${this.renderEditionTechnicalDetails(technicalDialog)}</div><div class="form-actions edition-create-actions">${recoveryAction}${openLink}${closeButton}</div>${dialog.checkError ? `<div class="edition-error" role="alert">${this.escapeHtml(dialog.checkError)}</div>` : ''}`;
        }
        if (!draft) {
            const retryLabel = waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : 'Retry preview';
            return `${errorHtml}<div class="form-actions edition-create-actions"><button type="button" class="btn btn-primary" data-edition-dialog="confirm-create" disabled>Add edition</button><button type="button" class="btn btn-secondary" data-edition-dialog="retry" ${waiting || dialog.busy ? 'disabled' : ''}>${retryLabel}</button>${closeButton}</div>`;
        }
        const blockers = this.audibleImportBlockers(dialog, draft);
        const dryRun = Boolean(draft.dry_run || dialog.capability?.dry_run || dialog.runDryRun);
        const regionStatus = draft.region_status || 'unknown';
        const lookupFailed = (draft.warnings || []).some(warning => warning.code === 'audnex_lookup_failed');
        const regionMessage = regionStatus === 'confirmed'
            ? 'Audible region confirmed. Review the comparison, then submit to confirm this record.'
            : regionStatus === 'temporarily_unavailable'
                ? 'Audnexus lookup is temporarily unavailable. Audible import is unavailable until a regional match can be confirmed.'
                : lookupFailed
                    ? 'Audnexus could not verify a regional match for this audiobook. Audible import is unavailable.'
                    : 'Audnexus could not confirm a matching audiobook. Audible import is unavailable.';
        const comparisonHtml = draft.audnexus_record
            ? `<section class="audible-import-comparison" aria-label="Audiobookshelf and Audnexus/Audible comparison">
                <div class="audible-comparison-heading"><h4>Audiobookshelf</h4><h4>Audnexus/Audible</h4></div>
                ${this.audibleImportComparisonRows(draft)}
            </section>` : '';
        const identifier = this.displayedAudibleIdentifier(draft);
        const lookupSucceeded = regionStatus === 'confirmed' && Boolean(identifier && draft.audnexus_record);
        const regionHtml = `<div class="${lookupSucceeded ? 'edition-region confirmed' : 'edition-error'}" role="${lookupSucceeded ? 'status' : 'alert'}">${this.escapeHtml(regionMessage)}${identifier ? `<div><strong>Audible identifier:</strong> ${this.escapeHtml(identifier)}</div>` : ''}</div>`;
        const retryLabel = waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : 'Retry preview';
        const retryButton = lookupSucceeded ? '' : `<button type="button" class="btn btn-secondary" data-edition-dialog="retry" ${waiting || dialog.busy ? 'disabled' : ''}>${retryLabel}</button>`;
        const blockersHtml = blockers
            .filter(text => !['The regional Audnexus record must be confirmed by preview before importing.', 'Audnexus is temporarily unavailable. Retry the preview before confirming this import.'].includes(text))
            .map(text => `<div class="edition-error" data-blocker>${this.escapeHtml(text)}</div>`).join('');
        const canConfirm = blockers.length === 0 && !dialog.busy && !waiting && !dialog.loading;
        const confirmButton = dialog.retryCreate
            ? `<button type="button" class="btn btn-primary" data-edition-dialog="retry-create" ${canConfirm ? '' : 'disabled'}>${waiting ? `Retry in ${Math.ceil(waitMs / 1000)}s` : 'Retry add edition'}</button>`
            : `<button type="button" class="btn btn-primary" data-edition-dialog="confirm-create" ${canConfirm ? '' : 'disabled'}>${dialog.busy ? 'Creating…' : 'Add edition'}</button>`;
        const fallbackNotice = this.audiobookIdentifierFallbackActionEligible(dialog.record)
            ? '<div class="edition-warning" role="note">Audible import may select a different Hardcover book. Future syncs will use the imported match. Reading progress and history already saved on the previous Hardcover book will remain there; they are not moved or removed.</div>' : '';
        return `${dryRun ? '<div class="edition-dry-run">Dry run</div>' : ''}
            ${regionHtml}${comparisonHtml}${fallbackNotice}${this.renderAudibleImportWarnings(draft)}${blockersHtml}${errorHtml}
            <div class="form-actions edition-create-actions">
                ${confirmButton}
                ${retryButton}
                ${closeButton}
            </div>`;
    }

    // Builds the create POST body from the dialog's current form values.
    // Only changed fields are sent, except that clearing one ISBN also sends
    // the displayed counterpart so the server's ISBN correction can retain it.
    // Audiobook metadata is never sent because the server treats it as
    // preview-only. The Audible identifier is never user-entered; send it only
    // when Audiobookshelf and Audnexus already confirmed it. Otherwise the app
    // retries region discovery before submitting the import.
    buildEditionCreateBody(dialog, fields, resync) {
        const body = { run_id: dialog.runId, abs_item_id: String(dialog.record.book_id) };
        const isEbook = dialog.draft?.reading_format === 'ebook';
        if (isEbook) {
            for (const key of ['title', 'subtitle', 'asin', 'isbn_10', 'isbn_13', 'release_date', 'edition_format']) {
                const field = fields[key];
                if (field && field.value.trim() !== field.original.trim()) body[key] = field.value.trim();
            }
            if (body.isbn_10 === '' && !('isbn_13' in body) && fields.isbn_13) {
                body.isbn_13 = fields.isbn_13.value.trim();
            } else if (body.isbn_13 === '' && !('isbn_10' in body) && fields.isbn_10) {
                body.isbn_10 = fields.isbn_10.value.trim();
            }
        } else {
            const draft = dialog.draft || {};
            if (this.isAudibleImportDialog(dialog)) {
                const identifier = this.displayedAudibleIdentifier(draft);
                if (identifier) {
                    body.audible_identifier = identifier;
                    body.audnexus_confirmed = true;
                }
            } else {
                const candidate = draft.audible_identifier_candidate || {};
                const sourceASIN = draft.source_identifiers?.asin;
                if (/^[a-z0-9]{10}$/i.test(String(sourceASIN || '').trim())
                    && draft.region_status === 'confirmed' && candidate.asin && draft.confirmed_region) {
                    body.audible_identifier = `${candidate.asin}:${draft.confirmed_region}`;
                }
            }
        }
        if (resync) body.resync = true;
        return body;
    }

    readEditionFormFields() {
        const form = document.querySelector('#edition-modal-content .edition-form');
        const fields = {};
        form?.querySelectorAll('input[type="text"]').forEach(input => {
            fields[input.name] = { value: input.value, original: input.dataset.original || '' };
        });
        if (this.editionDialog?.mode === 'create') {
            this.editionDialog.fieldValues = Object.fromEntries(Object.entries(fields).map(([name, field]) => [name, field.value]));
        }
        return fields;
    }

    async submitEditionCreate() {
        const dialog = this.editionDialog;
        if (!dialog || this.editionActionsUnavailableForDialog(dialog) || dialog.mode !== 'create' || !dialog.draft || dialog.busy
            || ['unconfirmed', 'created', 'transport_unknown', 'failed'].includes(dialog.outcome)) return;
        if (dialog.retryAt && Date.now() < dialog.retryAt) return;
        if (this.isAudibleImportDialog(dialog) && this.audibleImportBlockers(dialog, dialog.draft).length) return;
        dialog.outcome = '';
        dialog.retryCreate = false;
        dialog.errorCode = '';
        dialog.errorHttpStatus = 0;
        const fields = this.readEditionFormFields();
        const resync = !dialog.draft.dry_run;
        const body = this.buildEditionCreateBody(dialog, fields, resync);
        dialog.submittedBody = { ...body };
        // Keep an immediate browser marker while the request is in flight.
        // The server persists the attempt before any catalogue write, so
        // browser storage availability is no longer a prerequisite for sending.
        const pending = {
            ...dialog, outcome: 'transport_unknown', recovery: null,
            transportError: 'The create request started, but no result was received before the page reloaded. Check Hardcover, then run a new sync before trying again.'
        };
        this.savePendingEditionRecovery(pending);
        dialog.busy = true;
        dialog.error = '';
        this.rememberEditionAction(dialog, { outcome: 'transport_unknown', error: pending.transportError });
        this.showEditionDialog();
        try {
            // The server allows up to 65s for this request (editionCreateRequestTimeout),
            // covering region discovery, the Hardcover write, and an optional resync;
            // the blanket status-poll timeout is far too short for it.
            const { response, data } = await this.fetchJsonWithTimeout(this.profileUrl(dialog.profileId, '/edition-drafts/create'), {
                method: 'POST', credentials: 'include', timeoutMs: 70000,
                headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
            });
            if (this.editionDialog !== dialog) return;
            dialog.busy = false;
            if (response.status === 429) this.startEditionPostRetryWait(dialog, response);
            const preWriteDenial = this.knownEditionCreatePreWriteDenial(response.status, data);
            if (response.status === 401) {
                if (preWriteDenial) this.clearPendingEditionRecovery(dialog.profileId, dialog.runId, dialog.record.book_id);
                this.closeEditionDialog(); this.handleAuthExpiry(); return;
            }
            const validSuccessEnvelope = response.ok && data?.success === true && this.isValidEditionCreateResult(
                data.data, dialog.record.book_id, dialog.draft.reading_format, dialog.record.hardcover_book_id,
                this.isAudibleImportDialog(dialog)
            );
            if (!validSuccessEnvelope && ['unconfirmed', 'created', 'failed', 'not_submitted'].includes(data?.outcome)) {
                this.rememberEditionAction(dialog, { ...data, http_status: response.status });
            }
            if (validSuccessEnvelope) {
                dialog.result = data.data;
                this.saveAddedEditionBookId(dialog.profileId, dialog.runId, dialog.record.book_id);
                this.clearPendingEditionRecovery(dialog.profileId, dialog.runId, dialog.record.book_id);
                const open = this.openSummary;
                if (open?.profileId === dialog.profileId && open.runContext?.runId === dialog.runId) {
                    open.editionActionRevision = (open.editionActionRevision || 0) + 1;
                    if (!open.addedEditionBookIds) open.addedEditionBookIds = new Set();
                    open.addedEditionBookIds.add(String(dialog.record.book_id));
                    this.refreshEditionActionStates(open);
                }
                this.showToast('Edition added. The next sync will use it.', 'success');
                this.loadStatuses();
            } else {
                const outcome = String(data?.outcome || '').toLowerCase();
                if (outcome === 'unconfirmed') {
                    dialog.recovery = {
                        runId: dialog.submittedBody.run_id,
                        absItemId: dialog.submittedBody.abs_item_id,
                        audibleIdentifier: data?.data?.audible_identifier || dialog.submittedBody.audible_identifier || '',
                        recoveryToken: data?.data?.recovery_token || '',
                        hardcoverBookId: data?.data?.hardcover_book_id || ''
                    };
                    dialog.recoveryTitle = data?.data?.title || dialog.record.title || 'this audiobook';
                    dialog.recoveryBookId = dialog.recovery.hardcoverBookId;
                    dialog.recoveryHttpStatus = response.status;
                    dialog.recoveryErrorCode = data?.error_code || '';
                    dialog.error = '';
                    if (!dialog.recovery.recoveryToken) {
                        dialog.outcome = 'transport_unknown';
                        dialog.errorHttpStatus = response.status;
                        dialog.errorCode = data?.error_code || '';
                        dialog.transportError = 'The import result is unknown because this response did not include a recovery token. Inspect Hardcover, then close this dialog and run a new sync to refresh the match before taking further action.';
                    } else {
                        dialog.outcome = 'unconfirmed';
                    }
                    this.savePendingEditionRecovery(dialog);
                } else if (outcome === 'created') {
                    dialog.outcome = 'created';
                    dialog.recovery = {
                        runId: dialog.submittedBody.run_id,
                        absItemId: dialog.submittedBody.abs_item_id,
                        audibleIdentifier: data?.data?.audible_identifier || dialog.submittedBody.audible_identifier || '',
                        recoveryToken: data?.data?.recovery_token || '',
                        hardcoverBookId: data?.data?.hardcover_book_id || ''
                    };
                    dialog.recoveryBookId = dialog.recovery?.hardcoverBookId || '';
                    dialog.recoveryHttpStatus = response.status;
                    dialog.recoveryErrorCode = data?.error_code || '';
                    dialog.error = this.apiErrorMessage(data, 'Hardcover created the edition, but the app could not save its local match. Check Hardcover before trying again.');
                    this.savePendingEditionRecovery(dialog);
                } else {
                    const message = this.apiErrorMessage(data, '');
                    if (!outcome && preWriteDenial) {
                        dialog.outcome = 'not_submitted';
                        dialog.errorHttpStatus = response.status;
                        dialog.errorCode = data?.error?.code || data?.error_code || '';
                        dialog.error = this.editionCreateErrorMessage(response.status, message || preWriteDenial.message);
                        dialog.retryCreate = true;
                        this.rememberEditionAction(dialog, { outcome: 'not_submitted', error: dialog.error,
                            error_code: dialog.errorCode, http_status: response.status });
                        this.clearPendingEditionRecovery(dialog.profileId, dialog.runId, dialog.record.book_id);
                    } else if (!outcome) {
                        dialog.outcome = 'transport_unknown';
                        dialog.errorHttpStatus = response.status;
                        dialog.errorCode = data?.error?.code || data?.error_code || '';
                        const context = message ? `${this.editionCreateErrorMessage(response.status, message)} ` : `The server returned no usable confirmation (HTTP ${response.status}). `;
                        dialog.transportError = `${context}The import result is unknown; inspect Hardcover, then run a new sync before trying again.`;
                        dialog.error = '';
                        this.savePendingEditionRecovery(dialog);
                    } else {
                        dialog.outcome = outcome;
                        const fallback = response.status === 403 && !message
                            ? 'The server returned HTTP 403 without a readable explanation. Review the profile access before trying again.'
                            : this.editionFailureMessage(outcome, response.status);
                        dialog.editionProblem = this.editionReportDetails(outcome, data);
                        // Catalogue report guidance is final and self-contained, so it
                        // omits the generic stale-record hint added for other 409s.
                        dialog.error = dialog.editionProblem
                            ? message
                            : response.status === 403 && !message
                                ? fallback
                                : this.editionCreateErrorMessage(response.status, message || fallback);
                        dialog.errorCode = data?.error_code || '';
                        dialog.errorHttpStatus = response.status;
                        dialog.retryCreate = outcome === 'not_submitted';
                    }
                    if (['not_submitted', 'failed'].includes(outcome)) this.clearPendingEditionRecovery(dialog.profileId, dialog.runId, dialog.record.book_id);
                }
                if (response.status === 409) this.loadStatuses();
            }
        } catch (error) {
            if (this.editionDialog !== dialog) return;
            dialog.busy = false;
            dialog.outcome = 'transport_unknown';
            dialog.transportError = error?.name === 'AbortError' || /timed? ?out/i.test(String(error?.message || ''))
                ? 'The request timed out before the app received a result.'
                : 'The request ended before the app received a result.';
            dialog.error = '';
            this.savePendingEditionRecovery(dialog);
        }
        this.showEditionDialog();
    }

    editionCreateErrorMessage(status, message) {
        if (status === 403) return `Permission denied: ${message}`;
        if (status === 409) return `${message} The record may be stale, or a sync started after this page loaded; refresh and try again.`;
        return message;
    }

    knownEditionCreatePreWriteDenial(status, data) {
        if (data?.outcome) return null;
        const handlerError = typeof data?.error === 'string' ? data.error : '';
        const middlewareError = data?.error && typeof data.error === 'object' ? data.error : null;
        const message = middlewareError?.message;
        const code = middlewareError?.code;
        // Match authorizeProfileMetadata and AuthMiddleware.handleAuthError's pre-write envelopes.
        const handlerMessages = { 401: 'Authentication required', 403: 'Insufficient permissions', 404: 'Sync profile not found' };
        if (data?.success === false && handlerError === handlerMessages[status]) return { message: handlerError };
        if (status === 401 && code === 'authentication_required' && typeof message === 'string' && message.trim()) return { message };
        if (status === 403 && code === 'insufficient_permissions' && message === 'Insufficient permissions') return { message };
        return null;
    }

    editionFailureMessage(outcome, status) {
        if (outcome === 'not_submitted') return 'The import was not submitted to Hardcover. You can safely try again.';
        if (outcome === 'failed') return 'Hardcover rejected the import. Review the details on Hardcover, then run a new sync before trying again.';
        if (status === 503) return 'The service returned an unexpected 503 response. The import result is unknown; check Hardcover before trying again.';
        return `Edition creation failed (${status}). The import result may be unknown; check Hardcover before trying again.`;
    }

    renderOpenHardcoverLink(dialog) {
        const url = this.buildHardcoverBookURL({ ...dialog.record, hardcover_book_id: dialog.recoveryBookId || dialog.record.hardcover_book_id });
        return url ? `<a class="btn btn-secondary" href="${this.escapeHtmlAttribute(url)}" target="_blank" rel="noopener noreferrer">Open Hardcover</a>` : '';
    }

    renderEditionTechnicalDetails(dialog) {
        const status = Number(dialog.recoveryHttpStatus || dialog.errorHttpStatus || 0);
        const code = String(dialog.recoveryErrorCode || dialog.errorCode || '').replace(/[^a-zA-Z0-9_.-]/g, '').slice(0, 80);
        if (!status && !code) return '';
        return `<details class="edition-technical-details"><summary>Technical details</summary><div>${status ? `HTTP ${status}` : ''}${code ? `${status ? ' · ' : ''}Error code: ${this.escapeHtml(code)}` : ''}</div></details>`;
    }

    // Build report links only from verified positive edition IDs, never URLs
    // supplied by an API response or restored browser data.
    editionReportDetails(outcome, data) {
        const code = String(data?.error_code || '');
        if (outcome !== 'failed' || !['hardcover_edition_wrong_format', 'hardcover_audible_mapping_missing'].includes(code)) return null;
        const editionId = String(data?.data?.hardcover_edition_id ?? '');
        if (!/^\d+$/.test(editionId) || Number(editionId) <= 0) return null;
        return { editionId, editionURL: `https://hardcover.app/editions/${editionId}`, mappingMissing: code === 'hardcover_audible_mapping_missing' };
    }

    renderEditionReport(dialog) {
        const details = dialog.editionProblem;
        const title = details.mappingMissing ? 'Hardcover edition is missing its Audible mapping' : 'Hardcover returned a non-audiobook edition';
        const message = dialog.error || (details.mappingMissing
            ? `Hardcover returned edition ${details.editionId} without a confirmed regional Audible mapping. The match was not saved.`
            : `Hardcover returned existing edition ${details.editionId}, which is not an audiobook. The match was not saved.`);
        const correction = details.mappingMissing
            ? 'ask for the regional Audible identifier to be linked to this audiobook edition'
            : 'ask for its format to be changed to Audiobook';
        return `<div class="edition-error" role="alert"><strong>${title}</strong>
            <p>${this.escapeHtml(message)}</p>
            <p>On the Hardcover edition page, sign in and use <strong>Report</strong> to ${correction}. Run a new sync after Hardcover corrects the catalogue.</p>
            ${this.renderEditionTechnicalDetails(dialog)}</div>
            <div class="form-actions edition-create-actions"><a class="btn btn-primary" href="${this.escapeHtmlAttribute(details.editionURL)}" target="_blank" rel="noopener noreferrer" data-report-edition>Report a problem on Hardcover</a><button type="button" class="btn btn-warning" data-edition-dialog="close">Close</button></div>`;
    }

    renderEditionImportUnconfirmed(dialog) {
        if (!dialog.recovery?.recoveryToken) {
            const bookLink = this.renderOpenHardcoverLink(dialog);
            return `<div class="edition-warning" role="alert"><strong>Hardcover’s import result is still unconfirmed</strong>
                <p>No recovery token was returned, so the app cannot check this import safely. Inspect Hardcover, then close this dialog and run a new sync to refresh the match before taking further action.</p>
                ${this.renderEditionTechnicalDetails(dialog)}</div>
                <div class="form-actions edition-create-actions">${bookLink}<button type="button" class="btn btn-warning" data-edition-dialog="close">Close</button></div>`;
        }
        const openLink = this.renderOpenHardcoverLink(dialog);
        const submittedTitle = dialog.recoveryTitle || dialog.record.title || 'this audiobook';
        const technical = this.renderEditionTechnicalDetails(dialog);
        const waitMs = Math.max(0, (dialog.retryAt || 0) - Date.now());
        return `<div class="edition-warning" role="alert"><strong>Hardcover’s import result is still unconfirmed</strong>
            <p>The request for “${this.escapeHtml(submittedTitle)}” was submitted, but the app could not confirm the result. Hardcover may still be processing it. Check the import status before trying again.</p>
            ${technical}</div>
            <div class="form-actions edition-create-actions"><button type="button" class="btn btn-primary" data-edition-dialog="check-import" ${dialog.busy || waitMs > 0 || !dialog.recovery?.recoveryToken ? 'disabled' : ''}>${waitMs > 0 ? `Retry in ${Math.ceil(waitMs / 1000)}s` : dialog.busy ? 'Checking…' : 'Check import status'}</button>${openLink}<button type="button" class="btn btn-warning" data-edition-dialog="close">Close</button></div>
            ${dialog.checkError ? `<div class="edition-error" role="alert">${this.escapeHtml(dialog.checkError)}</div>` : ''}`;
    }

    async checkEditionImport() {
        const dialog = this.editionDialog;
        const recovery = dialog?.recovery;
        if (!dialog || this.editionActionsUnavailableForDialog(dialog) || dialog.mode !== 'create' || !['unconfirmed', 'created'].includes(dialog.outcome) || !recovery?.recoveryToken || dialog.busy) return;
        if (dialog.retryAt && Date.now() < dialog.retryAt) return;
        dialog.busy = true;
        dialog.checkError = '';
        this.showEditionDialog();
        const payload = {
            run_id: recovery.runId,
            abs_item_id: recovery.absItemId,
            audible_identifier: recovery.audibleIdentifier
        };
        if (recovery.recoveryToken) payload.recovery_token = recovery.recoveryToken;
        try {
            const { response, data } = await this.fetchJsonWithTimeout(this.profileUrl(dialog.profileId, '/edition-drafts/check-import'), {
                method: 'POST', credentials: 'include', timeoutMs: 30000,
                headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload)
            });
            if (this.editionDialog !== dialog) return;
            dialog.busy = false;
            if (response.status === 429) this.startEditionPostRetryWait(dialog, response);
            if (response.status === 401) { this.closeEditionDialog(); this.handleAuthExpiry(); return; }
            if (['unconfirmed', 'created', 'failed'].includes(data?.outcome)) {
                this.rememberEditionAction(dialog, { ...data, http_status: response.status });
            }
            if (response.ok && data?.success === true && this.isValidEditionCreateResult(
                data.data, recovery.absItemId, dialog.draft?.reading_format || dialog.record.format,
                recovery.hardcoverBookId || dialog.record.hardcover_book_id, this.isAudibleImportDialog(dialog)
            )) {
                dialog.result = data.data;
                dialog.outcome = 'created';
                this.saveAddedEditionBookId(dialog.profileId, recovery.runId, recovery.absItemId);
                const open = this.openSummary;
                if (open?.profileId === dialog.profileId && open.runContext?.runId === recovery.runId) {
                    open.editionActionRevision = (open.editionActionRevision || 0) + 1;
                    if (!open.addedEditionBookIds) open.addedEditionBookIds = new Set();
                    open.addedEditionBookIds.add(String(recovery.absItemId));
                    this.refreshEditionActionStates(open);
                }
                this.showToast('Edition added. The next sync will use it.', 'success');
                this.loadStatuses();
            } else if (String(data?.outcome || '').toLowerCase() === 'unconfirmed') {
                recovery.audibleIdentifier = data?.data?.audible_identifier || recovery.audibleIdentifier;
                recovery.recoveryToken = data?.data?.recovery_token || recovery.recoveryToken;
                dialog.recoveryHttpStatus = response.status;
                dialog.recoveryErrorCode = data?.error_code || '';
                dialog.checkError = this.apiErrorMessage(data, 'Hardcover has not confirmed the import yet. It may still be processing; check again later.');
                this.savePendingEditionRecovery(dialog);
            } else if (String(data?.outcome || '').toLowerCase() === 'failed') {
                dialog.outcome = 'failed';
                dialog.recovery = null;
                dialog.recoveryHttpStatus = 0;
                dialog.recoveryErrorCode = '';
                dialog.errorHttpStatus = response.status;
                dialog.errorCode = data.error_code || '';
                dialog.error = this.apiErrorMessage(data, 'Hardcover confirmed that the import failed. Review the edition details before taking another action.');
                dialog.editionProblem = this.editionReportDetails('failed', data);
                dialog.checkError = '';
                this.clearPendingEditionRecovery(dialog.profileId, recovery.runId, recovery.absItemId);
            } else if (
                String(data?.outcome || '').toLowerCase() === 'not_submitted'
                && ['edition_recovery_invalid', 'edition_create_conflict'].includes(String(data?.error_code || '').toLowerCase())
            ) {
                const serverMessage = this.apiErrorMessage(data, 'The recovery check is no longer valid.');
                dialog.outcome = 'transport_unknown';
                dialog.recovery = null;
                dialog.recoveryHttpStatus = 0;
                dialog.recoveryErrorCode = '';
                dialog.checkError = '';
                dialog.errorCode = data.error_code;
                dialog.errorHttpStatus = response.status;
                dialog.transportError = `${serverMessage} Open Hardcover to inspect the result, then close this dialog and run a new sync to refresh the match. This status check submitted no new import.`;
                this.rememberEditionAction(dialog, { outcome: 'transport_unknown', error: dialog.transportError,
                    error_code: dialog.errorCode, http_status: response.status });
                this.savePendingEditionRecovery(dialog);
            } else {
                dialog.checkError = this.apiErrorMessage(data, `Could not check the import status (HTTP ${response.status}).`);
            }
        } catch (error) {
            if (this.editionDialog !== dialog) return;
            dialog.busy = false;
            dialog.checkError = 'The status check did not finish. No new import was submitted; you can check again later.';
        }
        if (dialog.result) this.clearPendingEditionRecovery(dialog.profileId, recovery.runId, recovery.absItemId);
        this.showEditionDialog();
    }

    pendingEditionRecoveryKey(profileId, runId, bookId) {
        const userId = this.currentUser?.id ? String(this.currentUser.id) : (this.authEnabled ? 'authenticated' : 'anonymous');
        return `abs-hardcover-pending-edition:${encodeURIComponent(userId)}:${encodeURIComponent(String(profileId))}:${encodeURIComponent(String(runId))}:${encodeURIComponent(String(bookId))}`;
    }

    editionRequestLabel(saved) {
        if (saved.outcome === 'failed') return 'Review edition request';
        if (saved.outcome === 'not_submitted') return 'Retry add edition';
        return 'Resolve pending edition request';
    }

    rememberEditionAction(dialog, action) {
        const open = this.openSummary;
        if (!dialog.submittedBody || open?.profileId !== dialog.profileId || open.runContext?.runId !== dialog.runId) return;
        const record = open.records?.get(String(dialog.record.book_id));
        if (record) {
            open.editionActionRevision = (open.editionActionRevision || 0) + 1;
            open.records.set(String(record.book_id), { ...record,
                edition_action: { ...action, submitted_body: { ...dialog.submittedBody } } });
            this.refreshEditionActionStates(open);
        }
    }

    // Run details carry the durable server result. Session storage only covers
    // a request whose response has not reached this browser yet.
    editionRequestState(record, open) {
        const action = record?.edition_action;
        const body = action?.submitted_body;
        if (action && ['unconfirmed', 'created', 'transport_unknown', 'failed', 'not_submitted'].includes(action.outcome)
            && body && String(body.run_id) === String(open.runContext?.runId)
            && String(body.abs_item_id) === String(record.book_id)) {
            const data = action.data || {};
            const recoverable = ['unconfirmed', 'created'].includes(action.outcome);
            return {
                outcome: action.outcome, submittedBody: body, error: action.error || '',
                errorCode: action.error_code || '', errorHttpStatus: action.http_status || 0,
                recoveryHttpStatus: recoverable ? action.http_status || 0 : 0,
                recoveryErrorCode: recoverable ? action.error_code || '' : '',
                recoveryBookId: data.hardcover_book_id || record.hardcover_book_id,
                recovery: recoverable ? {
                    runId: body.run_id, absItemId: body.abs_item_id,
                    audibleIdentifier: data.audible_identifier || body.audible_identifier || '',
                    recoveryToken: data.recovery_token || '',
                    hardcoverBookId: data.hardcover_book_id || record.hardcover_book_id
                } : null,
                editionProblem: this.editionReportDetails(action.outcome, action),
                transportError: action.outcome === 'transport_unknown' ? action.error || 'The import result is unknown. Inspect Hardcover, then run a new sync before trying again.' : '',
                fieldValues: Object.fromEntries(['title', 'subtitle', 'asin', 'isbn_10', 'isbn_13', 'release_date', 'edition_format']
                    .filter(key => typeof body[key] === 'string').map(key => [key, body[key]]))
            };
        }
        return this.loadPendingEditionRecovery(open.profileId, open.runContext?.runId, record.book_id);
    }

    isValidEditionCreateResult(data, absItemId, readingFormat, hardcoverBookId, allowResolvedBookId = false) {
        if (!data || typeof data !== 'object' || Array.isArray(data)) return false;
        const positiveId = value => /^\d+$/.test(String(value ?? '')) && Number(value) > 0;
        return String(data.abs_item_id ?? '') === String(absItemId)
            && String(data.reading_format ?? '').toLowerCase() === String(readingFormat ?? '').toLowerCase()
            && ['created', 'loaded', 'reused', 'existing'].includes(String(data.status ?? '').toLowerCase())
            && positiveId(data.hardcover_book_id)
            && positiveId(data.hardcover_edition_id)
            && (allowResolvedBookId || (positiveId(hardcoverBookId) && String(data.hardcover_book_id) === String(hardcoverBookId)));
    }

    loadPendingEditionRecovery(profileId, runId, bookId) {
        this.pendingEditionRecoveries ||= new Map();
        const key = this.pendingEditionRecoveryKey(profileId, runId, bookId);
        if (this.pendingEditionRecoveries.has(key)) return this.pendingEditionRecoveries.get(key);
        try {
            const raw = window.sessionStorage?.getItem(key);
            if (!raw) return null;
            const saved = JSON.parse(raw);
            const recovery = saved?.recovery;
            const body = saved?.submittedBody;
            const outcome = saved?.outcome || 'unconfirmed';
            if (!['unconfirmed', 'created', 'transport_unknown'].includes(outcome)
                || !body || String(body.run_id) !== String(runId) || String(body.abs_item_id) !== String(bookId)) return null;
            if (outcome === 'unconfirmed' && !recovery?.recoveryToken) {
                saved.outcome = 'transport_unknown';
                saved.recovery = null;
                saved.errorHttpStatus ||= saved.recoveryHttpStatus || 0;
                saved.errorCode ||= saved.recoveryErrorCode || '';
                saved.transportError = 'The import result is unknown because this saved request has no recovery token. Inspect Hardcover, then run a new sync to refresh the match before taking further action.';
                return saved;
            }
            if (outcome !== 'transport_unknown' && recovery && (
                typeof recovery.recoveryToken !== 'string'
                || typeof recovery.audibleIdentifier !== 'string' || !recovery.audibleIdentifier
                || String(recovery.runId) !== String(runId) || String(recovery.absItemId) !== String(bookId)
                || (body.audible_identifier && String(body.audible_identifier) !== recovery.audibleIdentifier))) {
                saved.recovery = null;
            }
            return saved;
        } catch (_) {
            return null;
        }
    }

    savePendingEditionRecovery(dialog) {
        if (!dialog?.submittedBody || (!dialog.recovery && dialog.outcome !== 'transport_unknown')) return;
        this.pendingEditionRecoveries ||= new Map();
        const key = this.pendingEditionRecoveryKey(dialog.profileId, dialog.runId, dialog.record.book_id);
        const saved = {
            recovery: dialog.recovery || null, submittedBody: dialog.submittedBody,
            title: dialog.recoveryTitle || dialog.record.title || '', draft: dialog.draft || null,
                outcome: dialog.outcome || 'unconfirmed', error: dialog.error || '',
                recoveryBookId: dialog.recoveryBookId || '',
                transportError: dialog.transportError || '', errorHttpStatus: dialog.errorHttpStatus || 0,
            errorCode: dialog.errorCode || '', recoveryHttpStatus: dialog.recoveryHttpStatus || 0,
            recoveryErrorCode: dialog.recoveryErrorCode || ''
        };
        this.pendingEditionRecoveries.set(key, saved);
        try {
            if (!window.sessionStorage) return;
            const serialized = JSON.stringify(saved);
            window.sessionStorage.setItem(key, serialized);
        } catch (_) { /* Recovery remains available for the life of this dialog. */ }
    }

    clearPendingEditionRecovery(profileId, runId, bookId) {
        this.pendingEditionRecoveries?.delete(this.pendingEditionRecoveryKey(profileId, runId, bookId));
        try {
            window.sessionStorage?.removeItem(this.pendingEditionRecoveryKey(profileId, runId, bookId));
        } catch (_) { /* Storage can be unavailable in private browsing contexts. */ }
    }

    renderCreateResult(result) {
        const created = String(result.status || '').toLowerCase();
        const outcome = ['reused', 'existing', 'loaded'].includes(created)
            ? 'An existing Hardcover edition was reused.' : 'The Hardcover edition was created.';
        let resyncHtml = '';
        if (result.resync) {
            const r = result.resync;
            const resyncMessage = !r.attempted ? 'Resync was not attempted'
                : r.outcome === 'skipped' ? 'Read status was not synced because this book was skipped'
                : r.outcome === 'needs_review' ? 'Read status was not synced because the match still needs review'
                : r.outcome === 'not_found' ? 'Read status was not synced because no matching Hardcover edition was found'
                : r.outcome === 'would_sync' ? 'Read status was not synced because this was a dry run'
                : 'Resync finished';
            resyncHtml = r.error
                ? `<div class="edition-error" data-resync-error>Edition saved, but the resync failed: ${this.escapeHtml(r.error)}</div>`
                : `<div class="edition-note" data-resync>${resyncMessage}${r.reason ? ` (${this.escapeHtml(r.reason)})` : ''}.</div>`;
        }
        return `<div class="edition-success" role="status">${outcome} The match is saved for the next sync.
            ${result.hardcover_title ? `<p><strong>Hardcover book:</strong> ${this.escapeHtml(result.hardcover_title)}</p>` : ''}
            <div class="book-meta"><span><strong>Hardcover book ID:</strong> ${this.escapeHtml(result.hardcover_book_id || '')}</span><span><strong>Edition ID:</strong> ${this.escapeHtml(result.hardcover_edition_id || '')}</span>${result.status ? `<span><strong>Status:</strong> ${this.escapeHtml(result.status)}</span>` : ''}</div></div>
            ${resyncHtml}
            <div class="form-actions edition-create-actions"><button type="button" class="btn btn-warning" data-edition-dialog="close">Close</button></div>`;
    }

    async openForgetDialog(bookId) {
        if (this.editionDialog?.mode === 'create' && this.editionDialog.busy) return;
        const open = this.openSummary;
        const record = open?.records?.get(String(bookId));
        if (!open || !record || this.isViewer() || open.runContext?.editionActionsUnavailable || !this.isMatchedRecord(record)) return;
        if (this.profileIsSyncing(open.profileId)) return;
        this.closeEditionDialog();
        const dialog = {
            mode: 'forget', profileId: open.profileId, runId: open.runContext?.runId, record, capability: null,
            loading: true, busy: false, error: '', result: null
        };
        this.editionDialog = dialog;
        this.showEditionDialog();
        try {
            const { response, data } = await this.fetchJsonWithTimeout(this.profileUrl(dialog.profileId, '/edition-capability'), { credentials: 'include' });
            if (this.editionDialog !== dialog) return;
            if (response.ok && data?.success) dialog.capability = data.data;
        } catch (_) {
            // If the capability check is unavailable, let the server decide.
        }
        if (this.editionDialog !== dialog) return;
        dialog.loading = false;
        this.showEditionDialog();
    }

    renderForgetBody(dialog) {
        const record = dialog.record;
        const dryRun = Boolean(dialog.capability?.dry_run);
        const syncing = this.profileIsSyncing(dialog.profileId);
        if (dialog.result) {
            const message = dialog.result.association_removed
                ? 'The saved match was forgotten. The next sync will run normal matching for this item; it may select the same edition again if Hardcover has not changed.'
                : dialog.result.dry_run && dialog.result.previous_resolution
                    ? 'No changes were made because this profile is in dry run; the saved match was retained.'
                    : 'No saved match was stored for this item, so nothing changed.';
            return `<div class="edition-success" role="status">${message}</div>
                <div class="form-actions"><button type="button" class="btn btn-secondary" data-edition-dialog="close">Close</button></div>`;
        }
        return `${dryRun ? '<div class="edition-dry-run">Dry run</div>' : ''}
            ${dialog.loading ? '<p role="status">Checking this profile…</p>' : ''}
            <div class="book-meta"><span><strong>Current Hardcover book:</strong> ${this.escapeHtml(record.hardcover_book_id)}</span>${record.edition_id ? `<span><strong>Current edition:</strong> ${this.escapeHtml(record.edition_id)}</span>` : ''}</div>
            <p>If a saved match exists, this removes only that match and this app's sync checkpoint for the item. Nothing is deleted from Hardcover. The next sync reruns normal matching and may select the same edition again if Hardcover has not changed. If no saved match exists, forgetting is a no-op.</p>
            ${dryRun ? '<div class="edition-error" data-blocker>Forgetting a match is disabled while this profile is in dry run.</div>' : ''}
            ${syncing ? '<div class="edition-error" data-blocker>A sync is running for this profile; try again when it finishes.</div>' : ''}
            ${dialog.error ? `<div class="edition-error" role="alert">${this.escapeHtml(dialog.error)}</div>` : ''}
            <div class="form-actions">
                <button type="button" class="btn btn-primary" data-edition-dialog="confirm-forget" ${dialog.loading || dryRun || syncing || dialog.busy ? 'disabled' : ''}>${dialog.busy ? 'Forgetting…' : 'Forget match'}</button>
                <button type="button" class="btn btn-secondary" data-edition-dialog="close">Cancel</button>
            </div>`;
    }

    async submitForget() {
        const dialog = this.editionDialog;
        if (!dialog || this.editionActionsUnavailableForDialog(dialog) || dialog.mode !== 'forget' || dialog.loading || dialog.busy) return;
        dialog.busy = true;
        dialog.error = '';
        this.showEditionDialog();
        try {
            const { response, data } = await this.fetchJsonWithTimeout(
                this.profileUrl(dialog.profileId, `/edition-associations/${encodeURIComponent(dialog.record.book_id)}`),
                { method: 'DELETE', credentials: 'include' });
            if (this.editionDialog !== dialog) return;
            dialog.busy = false;
            if (response.status === 401) { this.closeEditionDialog(); this.handleAuthExpiry(); return; }
            if (response.ok && data?.success) {
                dialog.result = data.data || {};
                this.loadStatuses();
            } else {
                dialog.error = response.status === 409
                    ? `${this.apiErrorMessage(data, 'A sync is in progress.')} A sync may have started after this page loaded; try again when it finishes.`
                    : this.apiErrorMessage(data, `Forgetting the match failed (${response.status}).`);
                if (response.status === 409) this.loadStatuses();
            }
        } catch (error) {
            if (this.editionDialog !== dialog) return;
            dialog.busy = false;
            dialog.error = `The request did not finish: ${error.message}`;
        }
        this.showEditionDialog();
    }

    async handleAddProfile(event) {
        if (this.isViewer()) return;
        const formData = new FormData(event.target);
        const profileId = String(formData.get('id') || '');
        if (profileId.length > 244) {
            this.showToast('Profile ID must be 244 characters or fewer.', 'error');
            return;
        }
        const collections = this.readCollectionSettings(formData);
        if (!collections) return;
        const profileData = {
            id: profileId,
            name: formData.get('name'),
            audiobookshelf_url: formData.get('audiobookshelf_url'),
            audiobookshelf_token: formData.get('audiobookshelf_token'),
            hardcover_token: formData.get('hardcover_token'),
                sync_config: {
                    incremental: formData.get('incremental') === 'on',
                    min_change_threshold: 60,
                libraries: {
                    include: this.parseCommaSeparated(formData.get('include_libraries')),
                    exclude: this.parseCommaSeparated(formData.get('exclude_libraries'))
                },
                minimum_progress: parseFloat(formData.get('minimum_progress')),
                sync_want_to_read: formData.get('sync_want_to_read') === 'on',
                process_unread_books: formData.get('process_unread_books') === 'on',
                sync_owned: formData.get('sync_owned') === 'on',
                active_progress_only: formData.get('active_progress_only') === 'on',
                preserve_dnf: formData.get('preserve_dnf') === 'on',
                ownership_recheck_days: Number(formData.get('ownership_recheck_days') ?? 30),
                include_ebooks: formData.get('include_ebooks') === 'on',
                dry_run: formData.get('dry_run') === 'on',
                test_book_filter: '',
                test_book_limit: 0,
                audnexus_region: formData.get('audnexus_region') || '',
                ...collections
            }
        };
        const mutationKey = 'create-profile';
        const mutation = this.beginSessionMutation(mutationKey);

        try {
            this.showLoading();
            const response = await fetch('/api/profiles', {
                method: 'POST',
                headers: {
                    'Content-Type': 'application/json'
                },
                body: JSON.stringify(profileData),
                ...(mutation.controller ? { signal: mutation.controller.signal } : {})
            });

            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            const data = await response.json();
            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;

            if (data.success) {
                this.showToast('Profile created successfully!', 'success');
                event.target.reset();
                this.applyCreateProfileDefaults();
                this.loadProfiles();
                this.showTab('users');
            } else {
                this.showToast('Failed to create profile: ' + data.error, 'error');
            }
        } catch (error) {
            if (!this.isCurrentSessionMutation(mutationKey, mutation) || error.name === 'AbortError') return;
            this.showToast('Error creating profile: ' + error.message, 'error');
        } finally {
            if (this.finishSessionMutation(mutationKey, mutation) && this.sessionMutationRequests.size === 0) {
                this.hideLoading();
            }
        }
    }

    async editProfile(profileId) {
        if (this.isViewer()) return;
        const authGeneration = this.authSessionGeneration;
        this.editProfileRequest?.controller?.abort();
        const request = {
            controller: typeof AbortController === 'undefined' ? null : new AbortController()
        };
        this.editProfileRequest = request;
        const isCurrentRequest = () => this.authSessionGeneration === authGeneration
            && this.editProfileRequest === request
            && !request.controller?.signal.aborted;
        try {
            this.showLoading();
            
            // Check authentication status first
            if (this.authEnabled && !this.currentUser) {
                this.showToast('Please log in to edit profiles', 'error');
                this.redirectToLogin();
                return;
            }
            
            const response = await fetch(this.profileUrl(profileId), {
                method: 'GET',
                credentials: 'include', // Include session cookies
                headers: {
                    'Content-Type': 'application/json'
                },
                ...(request.controller ? { signal: request.controller.signal } : {})
            });

            if (!isCurrentRequest()) return;
            
            // Handle authentication errors specifically
            if (response.status === 401 || response.status === 403) {
                this.showToast('Authentication required. Please log in.', 'error');
                this.redirectToLogin();
                return;
            }
            
            if (!isCurrentRequest()) return;
            const data = await response.json();
            if (!isCurrentRequest()) return;

            if (response.ok && data.success) {
                this.currentEditUser = data.data;
                this.showEditModal();
            } else {
                // Handle different types of errors
                if (data.error && data.error.code === 'authentication_required') {
                    this.showToast('Authentication required. Please log in.', 'error');
                    this.redirectToLogin();
                } else if (response.status === 400) {
                    this.showToast('Invalid profile ID: ' + profileId, 'error');
                } else {
                    this.showToast('Failed to load profile data: ' + (data.error?.message || data.error || 'Unknown error'), 'error');
                }
            }
        } catch (error) {
            if (!isCurrentRequest() || error.name === 'AbortError') return;
            this.showToast('Error loading profile data: ' + error.message, 'error');
        } finally {
            if (this.editProfileRequest === request) {
                this.editProfileRequest = null;
                if (authGeneration === this.authSessionGeneration) this.hideLoading();
            }
        }
    }

    showEditModal() {
        const user = this.currentEditUser;
        const config = user.sync_config || {};
        
        // Basic user fields - use correct data structure from ProfileWithTokens
        document.getElementById('edit-user-id').value = user.profile.id;
        document.getElementById('edit-user-name').value = user.profile.name;
        document.getElementById('edit-abs-url').value = user.audiobookshelf_url;
        
        // Sync configuration fields
        document.getElementById('edit-incremental').checked = this.toBool(config.incremental, false);
        document.getElementById('edit-minimum-progress').value = config.minimum_progress || 0.01;
        document.getElementById('edit-sync-want-to-read').checked = this.toBool(config.sync_want_to_read, true);
        document.getElementById('edit-process-unread-books').checked = this.toBool(config.process_unread_books, true);
        document.getElementById('edit-sync-owned').checked = this.toBool(config.sync_owned, true);
        document.getElementById('edit-active-progress-only').checked = this.toBool(config.active_progress_only, false);
        document.getElementById('edit-preserve-dnf').checked = this.toBool(config.preserve_dnf, true);
        document.getElementById('edit-ownership-recheck-days').value = config.ownership_recheck_days ?? 30;
        const includeEbooksEl = document.getElementById('edit-include-ebooks');
        if (includeEbooksEl) {
            includeEbooksEl.checked = this.toBool(config.include_ebooks, false);
        }
        document.getElementById('edit-dry-run').checked = this.toBool(config.dry_run, false);
        
        // Library filters
        const libraries = config.libraries || {};
        document.getElementById('edit-include-libraries').value = (libraries.include || []).join(', ');
        document.getElementById('edit-exclude-libraries').value = (libraries.exclude || []).join(', ');
        
        // Audnexus region
        document.getElementById('edit-audnexus-region').value = config.audnexus_region || '';

        // Collection settings
        document.getElementById('edit-collection-mode').value = this.toBool(config.collection_only, false)
            ? 'only' : this.toBool(config.sync_collections, false) ? 'with-progress' : 'off';
        document.getElementById('edit-collection-newest-first').checked = this.toBool(config.collection_newest_first, false);
        document.getElementById('edit-collection-targets').value = config.collection_targets?.length
            ? JSON.stringify(config.collection_targets, null, 2) : '';
        document.getElementById('edit-collection-list-sources').value = config.list_sources?.length
            ? JSON.stringify(config.list_sources, null, 2) : '';
        document.getElementById('edit-collection-aliases').value = Object.keys(config.collection_aliases || {}).length
            ? JSON.stringify(config.collection_aliases, null, 2) : '';

        document.getElementById('edit-user-modal').style.display = 'block';
    }

    closeEditModal() {
        const modal = document.getElementById('edit-user-modal');
        if (modal) {
            modal.style.display = 'none';
        }
        // Ensure loading overlay is hidden when modal is closed
        this.hideLoading();
        this.currentEditUser = null;
    }

    async handleEditProfile(event) {
        if (this.isViewer()) return;
        const formData = new FormData(event.target);
        const userId = formData.get('id');
        const collections = this.readCollectionSettings(formData);
        if (!collections) return;

        // Update user name
        const userUpdateData = {
            name: formData.get('name')
        };

        // Update user config with form data
        const configUpdateData = {
            audiobookshelf_url: formData.get('audiobookshelf_url'),
            audiobookshelf_token: formData.get('audiobookshelf_token'),
            hardcover_token: formData.get('hardcover_token'),
                sync_config: {
                    incremental: formData.get('incremental') === 'on',
                    min_change_threshold: 60,
                libraries: {
                    include: this.parseCommaSeparated(formData.get('include_libraries')),
                    exclude: this.parseCommaSeparated(formData.get('exclude_libraries'))
                },
                minimum_progress: parseFloat(formData.get('minimum_progress')),
                sync_want_to_read: formData.get('sync_want_to_read') === 'on',
                process_unread_books: formData.get('process_unread_books') === 'on',
                sync_owned: formData.get('sync_owned') === 'on',
                active_progress_only: formData.get('active_progress_only') === 'on',
                preserve_dnf: formData.get('preserve_dnf') === 'on',
                ownership_recheck_days: Number(formData.get('ownership_recheck_days') ?? 30),
                include_ebooks: formData.get('include_ebooks') === 'on',
                dry_run: formData.get('dry_run') === 'on',
                test_book_filter: '',
                test_book_limit: 0,
                audnexus_region: formData.get('audnexus_region') || '',
                ...collections
            }
        };
        const mutationKey = 'edit-profile';
        const mutation = this.beginSessionMutation(mutationKey);

        try {
            this.showLoading();
            
            // Update user
            const userResponse = await fetch(this.profileUrl(userId), {
                method: 'PUT',
                headers: {
                    'Content-Type': 'application/json'
                },
                body: JSON.stringify(userUpdateData),
                ...(mutation.controller ? { signal: mutation.controller.signal } : {})
            });

            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            const userData = await userResponse.json();
            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            if (!userData.success) {
                throw new Error(userData.error);
            }

            // Update config
            const configResponse = await fetch(this.profileUrl(userId, '/config'), {
                method: 'PUT',
                headers: {
                    'Content-Type': 'application/json'
                },
                body: JSON.stringify(configUpdateData),
                ...(mutation.controller ? { signal: mutation.controller.signal } : {})
            });

            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            const configData = await configResponse.json();
            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            if (!configData.success) {
                throw new Error(configData.error);
            }

            this.showToast('Profile updated successfully!', 'success');
            this.closeEditModal();
            this.loadProfiles();
        } catch (error) {
            if (!this.isCurrentSessionMutation(mutationKey, mutation) || error.name === 'AbortError') return;
            this.showToast('Error updating profile: ' + error.message, 'error');
        } finally {
            if (this.finishSessionMutation(mutationKey, mutation) && this.sessionMutationRequests.size === 0) {
                this.hideLoading();
            }
        }
    }

    async deleteProfile(profileId) {
        if (this.isViewer()) return;
        if (!confirm('Are you sure you want to delete this sync profile? This action cannot be undone.')) {
            return;
        }
        const mutationKey = `delete-profile:${String(profileId)}`;
        const mutation = this.beginSessionMutation(mutationKey);

        try {
            this.showLoading();
            const response = await fetch(this.profileUrl(profileId), {
                method: 'DELETE',
                ...(mutation.controller ? { signal: mutation.controller.signal } : {})
            });

            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            const data = await response.json();
            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;

            if (data.success) {
                this.actionErrors.delete(profileId);
                this.showToast('Profile deleted successfully!', 'success');
                if (this.openSummary?.profileId === profileId) {
                    this.clearOpenSummary();
                }
                this.loadProfiles();
                this.loadStatuses();
            } else {
                this.showToast('Failed to delete profile: ' + (data.error || 'Unknown error'), 'error');
            }
        } catch (error) {
            if (!this.isCurrentSessionMutation(mutationKey, mutation) || error.name === 'AbortError') return;
            this.showToast('Error deleting profile: ' + error.message, 'error');
        } finally {
            if (this.finishSessionMutation(mutationKey, mutation) && this.sessionMutationRequests.size === 0) {
                this.hideLoading();
            }
        }
    }

    async startSync(profileId) {
        if (this.isViewer()) return;
        if (!profileId) {
            console.error('No profile ID provided for sync');
            this.showToast('Error: No profile ID provided', 'error');
            return;
        }
        const mutationKey = `start-sync:${String(profileId)}`;
        const mutation = this.beginSessionMutation(mutationKey);

        try {
            this.showLoading();
            const response = await fetch(this.profileUrl(profileId, '/sync'), {
                method: 'POST',
                headers: {
                    'Content-Type': 'application/json'
                },
                ...(mutation.controller ? { signal: mutation.controller.signal } : {})
            });

            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            const result = await response.json();
            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            
            if (response.status === 202 && result.success && result.data?.run_id && result.data?.state === 'queued') {
                const accepted = result.data;
                this.trackedRunIds.set(String(profileId), {
                    runId: String(accepted.run_id),
                    acceptedAfterSequence: this.statusLoadSequence
                });
                this.actionErrors.delete(profileId);
                this.applyAcceptedRun(profileId, accepted);
                this.renderStatuses();
                this.showToast('Sync accepted and queued', 'success');
                // Follow the authoritative run ID; processing may not have
                // started by the time this refresh returns.
                await this.loadStatuses();
            } else {
                throw new Error(result.error || 'Failed to start sync');
            }
        } catch (error) {
            if (!this.isCurrentSessionMutation(mutationKey, mutation) || error.name === 'AbortError') return;
            console.error('Error starting sync:', error);
            this.actionErrors.set(profileId, { action: 'Start sync', message: error.message });
            this.renderStatuses();
            this.showToast(`Error: ${error.message}`, 'error');
        } finally {
            if (this.finishSessionMutation(mutationKey, mutation) && this.sessionMutationRequests.size === 0) {
                this.hideLoading();
            }
        }
    }

    applyAcceptedRun(profileId, accepted) {
        const id = String(profileId);
        const queuedAt = accepted.queued_at;
        const profile = this.users.find(user => String(user?.id || '') === id);
        const zeroCounts = {
            synced: 0,
            already_current: 0,
            skipped: 0,
            needs_review: 0,
            not_found: 0,
            failed: 0,
            would_sync: 0
        };
        const previous = this.statuses[id] || {};
        this.statusRefreshError = null;
        this.statuses[id] = {
            ...previous,
            terminal_error: '',
            profile_id: profileId,
            profile_name: previous.profile_name || profile?.name || `Profile ${id}`,
            last_attempted_at: queuedAt,
            message: accepted.message || '',
            snapshot: {
                run_id: accepted.run_id,
                queued_at: queuedAt,
                processing_started_at: null,
                last_activity_at: null,
                last_processed_at: null,
                finished_at: null,
                dry_run: this.toBool(accepted.dry_run, false),
                state: 'queued',
                books_total: 0,
                processed_so_far: 0,
                unattempted_count: 0,
                outcome_counts: zeroCounts
            }
        };
    }

    async cancelSync(profileId) {
        if (this.isViewer()) return;
        if (!confirm('Are you sure you want to cancel the sync?')) {
            return;
        }

        if (!profileId) {
            console.error('No profile ID provided for cancel');
            this.showToast('Error: No profile ID provided', 'error');
            return;
        }
        const mutationKey = `cancel-sync:${String(profileId)}`;
        const mutation = this.beginSessionMutation(mutationKey);

        try {
            this.showLoading();
            const response = await fetch(this.profileUrl(profileId, '/sync'), {
                method: 'DELETE',
                ...(mutation.controller ? { signal: mutation.controller.signal } : {})
            });

            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            const result = await response.json();
            if (!this.isCurrentSessionMutation(mutationKey, mutation)) return;
            
            if (response.ok) {
                this.actionErrors.delete(profileId);
                this.renderStatuses();
                this.showToast('Sync cancelled', 'info');
                // The action acknowledgement only contains a message; reload
                // the authoritative status before updating the card.
                await this.loadStatuses();
            } else {
                throw new Error(result.error || 'Failed to cancel sync');
            }
        } catch (error) {
            if (!this.isCurrentSessionMutation(mutationKey, mutation) || error.name === 'AbortError') return;
            console.error('Error cancelling sync:', error);
            this.actionErrors.set(profileId, { action: 'Cancel sync', message: error.message });
            this.renderStatuses();
            this.showToast(`Error: ${error.message}`, 'error');
        } finally {
            if (this.finishSessionMutation(mutationKey, mutation) && this.sessionMutationRequests.size === 0) {
                this.hideLoading();
            }
        }
    }

    startAutoRefresh() {
        if (this.refreshInterval) return;

        // Refresh statuses every 5 seconds
        this.refreshInterval = setInterval(() => {
            if (this.autoRefreshEnabled &&
                (this.profileLoadFailed || document.getElementById('sync-tab').classList.contains('active'))) {
                if (this.activeStatusRequests > 0) return;
                if (this.profileLoadFailed && Date.now() < this.nextProfileRetryAt) return;
                this.loadStatuses({ silent: true });
            }
        }, 5000);
    }

    stopAutoRefresh() {
        if (this.refreshInterval) {
            clearInterval(this.refreshInterval);
            this.refreshInterval = null;
        }
    }

    toggleAutoRefresh() {
        this.autoRefreshEnabled = !this.autoRefreshEnabled;
        const button = document.getElementById('auto-refresh-toggle');
        if (button) {
            if (this.autoRefreshEnabled) {
                button.textContent = '⏸️ Pause Auto-Refresh';
                button.classList.remove('btn-warning');
                button.classList.add('btn-secondary');
            } else {
                button.textContent = '▶️ Resume Auto-Refresh';
                button.classList.remove('btn-secondary');
                button.classList.add('btn-warning');
            }
        }
    }

    showLoading() {
        const overlay = document.getElementById('loading-overlay');
        if (overlay) {
            overlay.classList.add('active');
            // Ensure the overlay is visible by setting display to flex
            overlay.style.display = 'flex';
        }
    }

    hideLoading() {
        const overlay = document.getElementById('loading-overlay');
        if (overlay) {
            overlay.classList.remove('active');
            // Hide the overlay completely after a short delay to allow for fade-out
            setTimeout(() => {
                if (overlay && !overlay.classList.contains('active')) {
                    overlay.style.display = 'none';
                }
            }, 300); // Match this with the CSS transition time
        }
    }

    showToast(message, type = 'info') {
        const container = document.getElementById('toast-container');
        const toast = document.createElement('div');
        toast.className = `toast ${type}`;
        toast.innerHTML = `
            ${this.escapeHtml(message)}
            <button class="toast-close" onclick="this.parentElement.remove()">&times;</button>
        `;

        container.appendChild(toast);

        // Auto-remove after 5 seconds
        setTimeout(() => {
            if (toast.parentElement) {
                toast.remove();
            }
        }, 5000);
    }

    parseCommaSeparated(value) {
        if (!value || value.trim() === '') {
            return [];
        }
        return value.split(',').map(item => item.trim()).filter(item => item.length > 0);
    }

    readCollectionSettings(formData) {
        const text = field => String(formData.get(field) || '').trim();
        const json = (value, fallback, label) => {
            if (!value) return fallback;
            try {
                return JSON.parse(value);
            } catch {
                throw new Error(`Enter valid JSON for ${label}.`);
            }
        };
        const name = value => typeof value === 'string' && value.trim() !== '';
        const target = row => name(row?.library_name) && name(row?.collection_name);
        try {
            const rawTargets = text('collection_targets');
            const targets = rawTargets.startsWith('[')
                ? json(rawTargets, [], 'Want to Read targets')
                : this.parseCommaSeparated(rawTargets).map(value => {
                    const separator = value.indexOf(':');
                    return separator < 0 ? null : {
                        library_name: value.slice(0, separator).trim(),
                        collection_name: value.slice(separator + 1).trim()
                    };
                });
            if (!Array.isArray(targets) || !targets.every(target)) {
                throw new Error('Enter a library and collection name for each Want to Read target.');
            }
            const lists = json(text('list_sources'), [], 'manual Hardcover lists');
            if (!Array.isArray(lists) || !lists.every(row => target(row) && Number.isSafeInteger(row.list_id) && row.list_id > 0)) {
                throw new Error('Enter a positive list ID, library name, and collection name for each manual list.');
            }
            const aliases = json(text('collection_aliases'), {}, 'verified ASIN aliases');
            if (!aliases || typeof aliases !== 'object' || Array.isArray(aliases) ||
                !Object.entries(aliases).every(([id, pair]) => /^\d+$/.test(id) && Array.isArray(pair) && pair.length === 2 && pair.every(name))) {
                throw new Error('Enter two ASINs for each Hardcover book ID: Hardcover first, then Audiobookshelf.');
            }
            const mode = text('collection_mode');
            return {
                sync_collections: mode === 'with-progress' || mode === 'only',
                collection_only: mode === 'only',
                collection_targets: targets,
                collection_newest_first: formData.get('collection_newest_first') === 'on',
                list_sources: lists,
                collection_aliases: aliases
            };
        } catch (error) {
            this.showToast(error.message, 'error');
            return null;
        }
    }

    escapeHtml(text) {
        const div = document.createElement('div');
        div.textContent = text;
        return div.innerHTML;
    }

    escapeHtmlAttribute(text) {
        return this.escapeHtml(text).replace(/"/g, '&quot;').replace(/'/g, '&#39;');
    }
}

if (typeof module !== 'undefined' && module.exports) {
    module.exports = { SyncProfileApp };
}

// Global functions for HTML onclick handlers
function showTab(tabName) {
    app.showTab(tabName);
}

function refreshUsers() {
    app.loadProfiles();
}

function refreshStatus() {
    app.loadStatuses();
}

function toggleAutoRefresh() {
    app.toggleAutoRefresh();
}

function togglePassword(inputId) {
    const input = document.getElementById(inputId);
    const button = input.nextElementSibling;
    
    if (input.type === 'password') {
        input.type = 'text';
        button.textContent = '🙈';
    } else {
        input.type = 'password';
        button.textContent = '👁️';
    }
}

function closeEditModal() {
    app.closeEditModal();
}

// Initialize the app when the page loads
let app;
document.addEventListener('DOMContentLoaded', () => {
    app = new SyncProfileApp();
    
    // Add event delegation for read more/less functionality
    document.addEventListener('click', (e) => {
        const readMoreLink = e.target.closest('.read-more');
        if (!readMoreLink) return;
        
        e.preventDefault();
        const container = readMoreLink.closest('.description-container');
        if (!container) return;
        
        const text = container.querySelector('.description-text');
        const fullText = container.querySelector('.description-full');
        
        if (text && fullText) {
            if (fullText.classList.contains('hidden')) {
                // Show full text
                text.classList.add('hidden');
                fullText.classList.remove('hidden');
                readMoreLink.textContent = 'Read less';
                
                // Scroll the full text into view if it's near the bottom of the viewport
                const containerRect = container.getBoundingClientRect();
                const viewportHeight = window.innerHeight || document.documentElement.clientHeight;
                
                if (containerRect.bottom > viewportHeight - 100) {
                    container.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
                }
            } else {
                // Show short text
                text.classList.remove('hidden');
                fullText.classList.add('hidden');
                readMoreLink.textContent = 'Read more';
                
                // Scroll the read more link into view if it's near the bottom
                const linkRect = readMoreLink.getBoundingClientRect();
                const viewportHeight = window.innerHeight || document.documentElement.clientHeight;
                
                if (linkRect.bottom > viewportHeight - 100) {
                    readMoreLink.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
                }
            }
        }
    });
});

// Clean up on page unload
window.addEventListener('beforeunload', () => {
    if (app) {
        app.stopAutoRefresh();
    }
});
