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
});
