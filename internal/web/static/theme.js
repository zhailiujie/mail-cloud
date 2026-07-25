(function(){
  var t = localStorage.getItem('theme') || 'dark';
  document.documentElement.setAttribute('data-theme', t);
  if (localStorage.getItem('sidebar-collapsed') === '1') {
    document.documentElement.classList.add('sidebar-collapsed');
  }
})();
function toggleTheme(){
  var t = document.documentElement.getAttribute('data-theme') === 'dark' ? 'light' : 'dark';
  document.documentElement.setAttribute('data-theme', t);
  localStorage.setItem('theme', t);
  updateThemeControls(t);
  window.dispatchEvent(new CustomEvent('app-theme-change', {detail: t}));
}
function updateThemeControls(t){
  document.querySelectorAll('.theme-btn').forEach(function(b){
    b.setAttribute('aria-pressed', t === 'light' ? 'true' : 'false');
  });
}
function toggleSidebar(){
  var collapsed = document.documentElement.classList.toggle('sidebar-collapsed');
  localStorage.setItem('sidebar-collapsed', collapsed ? '1' : '0');
  updateSidebarControl(collapsed);
}
function updateSidebarControl(collapsed){
  document.querySelectorAll('.sidebar-toggle').forEach(function(b){
    var label = collapsed ? '展开账号栏' : '收起账号栏';
    b.setAttribute('aria-label', label);
    b.setAttribute('title', label);
    b.setAttribute('aria-expanded', collapsed ? 'false' : 'true');
  });
}
document.addEventListener('DOMContentLoaded', function(){
  updateThemeControls(document.documentElement.getAttribute('data-theme'));
  updateSidebarControl(document.documentElement.classList.contains('sidebar-collapsed'));
  initConfirmDialog();
});

function initConfirmDialog(){
  var dialog = document.getElementById('appConfirmDialog');
  if (!dialog) return;
  var title = document.getElementById('confirmDialogTitle');
  var message = document.getElementById('confirmDialogMessage');
  var cancel = document.getElementById('confirmDialogCancel');
  var confirm = document.getElementById('confirmDialogSubmit');
  var pendingForm = null;
  var pendingSubmitter = null;

  document.addEventListener('submit', function(event){
    var form = event.target;
    if (!(form instanceof HTMLFormElement) || !form.dataset.confirm) return;
    if (form.dataset.confirmBypass === '1') {
      delete form.dataset.confirmBypass;
      return;
    }
    event.preventDefault();
    pendingForm = form;
    pendingSubmitter = event.submitter || null;
    title.textContent = form.dataset.confirmTitle || '确认删除';
    message.textContent = form.dataset.confirm;
    if (!dialog.open) dialog.showModal();
  });

  function closeDialog(){
    pendingForm = null;
    pendingSubmitter = null;
    if (dialog.open) dialog.close();
  }
  cancel.addEventListener('click', closeDialog);
  dialog.addEventListener('cancel', function(){
    pendingForm = null;
    pendingSubmitter = null;
  });
  dialog.addEventListener('click', function(event){
    if (event.target === dialog) closeDialog();
  });
  confirm.addEventListener('click', function(){
    if (!pendingForm) return closeDialog();
    var form = pendingForm;
    var submitter = pendingSubmitter;
    pendingForm = null;
    pendingSubmitter = null;
    form.dataset.confirmBypass = '1';
    dialog.close();
    if (submitter && form.contains(submitter)) form.requestSubmit(submitter);
    else form.requestSubmit();
  });
}
